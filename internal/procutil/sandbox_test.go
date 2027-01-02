package procutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultDeniedHostReadPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	extra1 := filepath.Join(t.TempDir(), "secrets", "auth.token")
	extra2 := filepath.Join(t.TempDir(), "secrets", "webhook.secret")

	got := DefaultDeniedHostReadPaths(home, []string{extra1, extra2, extra1, "", "/", "  "})
	want := []string{
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".aws"),
		filepath.Join(home, ".kube"),
		filepath.Join(home, ".config", "gcloud"),
		filepath.Join(home, ".npmrc"),
		filepath.Join(home, ".netrc"),
		extra1,
		extra2,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultDeniedHostReadPaths() = %#v, want %#v", got, want)
	}
}

func TestSandboxPolicyMarshalRoundTrip(t *testing.T) {
	orig := SandboxPolicy{
		Mode:               SandboxModeWorkspaceWrite,
		Backend:            SandboxBackendLandlock,
		WorktreePath:       "/work/repo",
		ScratchDir:         "/work/scratch",
		ExtraWritablePaths: []string{"/work/cache"},
		DeniedReadPaths:    []string{"/home/user/.ssh", "/etc/daemon/token"},
		AllowNetwork:       false,
		FailIfUnavailable:  true,
		TrampolineExe:      "/usr/bin/ace-lab",
		TrampolineArg:      "__ace_sandbox_exec",
	}

	envKey, envVal, err := EncodeSandboxPolicyEnv(orig)
	if err != nil {
		t.Fatalf("EncodeSandboxPolicyEnv: %v", err)
	}
	if envKey != SandboxPolicyEnvVar {
		t.Fatalf("envKey = %q, want %q", envKey, SandboxPolicyEnvVar)
	}

	decoded, ok, err := DecodeSandboxPolicyFromEnv(func(k string) (string, bool) {
		if k == envKey {
			return envVal, true
		}
		return "", false
	})
	if err != nil || !ok {
		t.Fatalf("DecodeSandboxPolicyFromEnv: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(decoded, orig) {
		t.Fatalf("decoded = %#v, want %#v", decoded, orig)
	}

	// Absent env returns (zero, false, nil).
	if _, found, err := DecodeSandboxPolicyFromEnv(func(string) (string, bool) { return "", false }); err != nil || found {
		t.Fatalf("absent env got found=%v err=%v, want false, nil", found, err)
	}

	// Invalid JSON fails closed.
	if _, found, err := DecodeSandboxPolicyFromEnv(func(string) (string, bool) { return "{bad", true }); err == nil || !found {
		t.Fatalf("invalid JSON got found=%v err=%v, want true, error", found, err)
	}

	// Invalid mode / backend fail closed.
	if _, err := MarshalSandboxPolicy(SandboxPolicy{Mode: "bogus"}); err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if _, err := MarshalSandboxPolicy(SandboxPolicy{Mode: SandboxModeReadOnly, Backend: "docker"}); err == nil {
		t.Fatal("expected error for invalid backend")
	}
}

func TestBuildBwrapArgs(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "worktree")
	scratch := filepath.Join(root, "scratch")
	extra := filepath.Join(root, "extra")
	deniedDir := filepath.Join(root, "home", ".ssh")
	deniedFile := filepath.Join(root, "home", ".npmrc")
	missingPath := filepath.Join(root, "home", ".netrc")

	for _, d := range []string{wt, scratch, extra, deniedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(deniedFile, []byte("//token=secret\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", deniedFile, err)
	}

	t.Run("workspace_write_masks_dir_and_file_after_binds_and_unshares_net", func(t *testing.T) {
		policy := SandboxPolicy{
			Mode:               SandboxModeWorkspaceWrite,
			WorktreePath:       wt,
			ScratchDir:         scratch,
			ExtraWritablePaths: []string{extra, wt}, // duplicate wt deduplicated
			DeniedReadPaths:    []string{deniedDir, deniedFile, missingPath, deniedFile},
			AllowNetwork:       false,
		}
		got, err := BuildBwrapArgs(policy, "/bin/sh", []string{"-lc", "echo hi"})
		if err != nil {
			t.Fatalf("BuildBwrapArgs: %v", err)
		}
		want := []string{
			"--ro-bind", "/", "/",
			"--unshare-pid",
			"--proc", "/proc",
			"--die-with-parent",
			"--new-session",
			"--bind", wt, wt,
			"--bind", scratch, scratch,
			"--bind", extra, extra,
			"--tmpfs", deniedDir, "--remount-ro", deniedDir,
			"--ro-bind", "/dev/null", deniedFile,
			"--unshare-net",
			"--", "/bin/sh", "-lc", "echo hi",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("BuildBwrapArgs() =\n%#v\nwant:\n%#v", got, want)
		}
	})

	t.Run("read_only_omits_writable_binds_remounts_denied_dir_ro_and_allows_network", func(t *testing.T) {
		policy := SandboxPolicy{
			Mode:               SandboxModeReadOnly,
			WorktreePath:       wt,
			ScratchDir:         scratch,
			ExtraWritablePaths: []string{extra},
			DeniedReadPaths:    []string{deniedDir, deniedFile, missingPath},
			AllowNetwork:       true,
		}
		got, err := BuildBwrapArgs(policy, "git", []string{"status"})
		if err != nil {
			t.Fatalf("BuildBwrapArgs: %v", err)
		}
		want := []string{
			"--ro-bind", "/", "/",
			"--unshare-pid",
			"--proc", "/proc",
			"--die-with-parent",
			"--new-session",
			"--tmpfs", deniedDir, "--remount-ro", deniedDir,
			"--ro-bind", "/dev/null", deniedFile,
			"--", "git", "status",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("BuildBwrapArgs() =\n%#v\nwant:\n%#v", got, want)
		}
	})

	t.Run("masks_symlinked_secret_both_link_and_target_and_non_regular_entries", func(t *testing.T) {
		realSecret := filepath.Join(root, "agenix-real", "secret.key")
		if err := os.MkdirAll(filepath.Dir(realSecret), 0o700); err != nil {
			t.Fatalf("mkdir agenix-real: %v", err)
		}
		if err := os.WriteFile(realSecret, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write realSecret: %v", err)
		}
		secretLink := filepath.Join(root, "secret.link")
		if err := os.Symlink(realSecret, secretLink); err != nil {
			t.Fatalf("symlink secret: %v", err)
		}
		danglingLink := filepath.Join(root, "dangling.link")
		if err := os.Symlink(filepath.Join(root, "does-not-exist"), danglingLink); err != nil {
			t.Fatalf("symlink dangling: %v", err)
		}
		sockPath := filepath.Join(root, "secret.sock")
		uln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix socket: %v", err)
		}
		defer func() {
			if cerr := uln.Close(); cerr != nil {
				t.Errorf("close unix socket: %v", cerr)
			}
		}()
		wtLink := filepath.Join(root, "wt-link")
		if err := os.Symlink(wt, wtLink); err != nil {
			t.Fatalf("symlink wt: %v", err)
		}

		policy := SandboxPolicy{
			Mode:            SandboxModeWorkspaceWrite,
			WorktreePath:    wtLink,
			DeniedReadPaths: []string{secretLink, danglingLink, sockPath},
			AllowNetwork:    true,
		}
		got, err := BuildBwrapArgs(policy, "/bin/true", nil)
		if err != nil {
			t.Fatalf("BuildBwrapArgs(symlinks/sock): %v", err)
		}
		joined := strings.Join(got, " ")
		for _, wantFragment := range []string{
			"--bind " + wtLink + " " + wtLink,
			"--bind " + wt + " " + wt,
			"--ro-bind /dev/null " + secretLink,
			"--ro-bind /dev/null " + realSecret,
			"--ro-bind /dev/null " + danglingLink,
			"--ro-bind /dev/null " + sockPath,
		} {
			if !strings.Contains(joined, wantFragment) {
				t.Fatalf("BuildBwrapArgs missing %q in:\n%s", wantFragment, joined)
			}
		}
	})

	t.Run("skips_children_inside_already_masked_denied_dir", func(t *testing.T) {
		parentDir := filepath.Join(root, "etc-ace")
		nestedDir := filepath.Join(parentDir, "nested")
		siblingDir := filepath.Join(root, "etc-ace-extra")
		outsideDir := filepath.Join(root, "outside-secret")
		for _, d := range []string{nestedDir, siblingDir, outsideDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		childFile := filepath.Join(parentDir, "token.secret")
		nestedFile := filepath.Join(nestedDir, "key.pem")
		siblingFile := filepath.Join(siblingDir, "sibling.secret")
		outsideFile := filepath.Join(outsideDir, "escaped.secret")
		for _, f := range []string{childFile, nestedFile, siblingFile, outsideFile} {
			if err := os.WriteFile(f, []byte("secret"), 0o600); err != nil {
				t.Fatalf("write %s: %v", f, err)
			}
		}
		danglingChild := filepath.Join(parentDir, "dangling.link")
		if err := os.Symlink(filepath.Join(root, "nonexistent-target"), danglingChild); err != nil {
			t.Fatalf("symlink dangling: %v", err)
		}
		escapeLink := filepath.Join(parentDir, "escape.link")
		if err := os.Symlink(outsideFile, escapeLink); err != nil {
			t.Fatalf("symlink escape: %v", err)
		}

		// Intentionally list child paths BEFORE parentDir to verify parent-first sorting.
		policy := SandboxPolicy{
			Mode:         SandboxModeWorkspaceWrite,
			WorktreePath: wt,
			DeniedReadPaths: []string{
				nestedFile,
				childFile,
				nestedDir,
				danglingChild,
				escapeLink,
				siblingFile,
				parentDir,
			},
			AllowNetwork: true,
		}
		got, err := BuildBwrapArgs(policy, "/bin/true", nil)
		if err != nil {
			t.Fatalf("BuildBwrapArgs(nested denied): %v", err)
		}
		joined := strings.Join(got, " ")
		wantParentMask := "--tmpfs " + parentDir + " --remount-ro " + parentDir
		if !strings.Contains(joined, wantParentMask) {
			t.Fatalf("BuildBwrapArgs missing parent mask %q in:\n%s", wantParentMask, joined)
		}
		for _, forbidden := range []string{
			"--ro-bind /dev/null " + childFile,
			"--ro-bind /dev/null " + nestedFile,
			"--tmpfs " + nestedDir,
			"--ro-bind /dev/null " + danglingChild,
			"--ro-bind /dev/null " + escapeLink,
		} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("BuildBwrapArgs must not mount child %q inside masked parent dir:\n%s", forbidden, joined)
			}
		}
		// Sibling with shared prefix and symlink target outside parentDir must still be masked.
		for _, wantMask := range []string{
			"--ro-bind /dev/null " + siblingFile,
			"--ro-bind /dev/null " + outsideFile,
		} {
			if !strings.Contains(joined, wantMask) {
				t.Fatalf("BuildBwrapArgs missing non-child mask %q in:\n%s", wantMask, joined)
			}
		}
	})

	t.Run("skips_missing_writable_paths_without_failing", func(t *testing.T) {
		missingScratch := filepath.Join(root, "missing-scratch")
		missingExtra := filepath.Join(root, "missing-extra")
		policy := SandboxPolicy{
			Mode:               SandboxModeWorkspaceWrite,
			WorktreePath:       wt,
			ScratchDir:         missingScratch,
			ExtraWritablePaths: []string{missingExtra},
			AllowNetwork:       true,
		}
		got, err := BuildBwrapArgs(policy, "/bin/true", nil)
		if err != nil {
			t.Fatalf("BuildBwrapArgs(missing writable): %v", err)
		}
		joined := strings.Join(got, " ")
		if !strings.Contains(joined, "--bind "+wt+" "+wt) {
			t.Fatalf("BuildBwrapArgs missing existing worktree bind in:\n%s", joined)
		}
		if strings.Contains(joined, missingScratch) || strings.Contains(joined, missingExtra) {
			t.Fatalf("BuildBwrapArgs must skip missing writable paths, got:\n%s", joined)
		}
	})

	t.Run("negative_inputs_rejected", func(t *testing.T) {
		cases := []struct {
			name   string
			policy SandboxPolicy
			exe    string
		}{
			{"empty_exe", SandboxPolicy{Mode: SandboxModeReadOnly}, ""},
			{"mode_off", SandboxPolicy{Mode: SandboxModeOff}, "/bin/true"},
			{"invalid_mode", SandboxPolicy{Mode: "invalid"}, "/bin/true"},
			{"root_writable", SandboxPolicy{Mode: SandboxModeWorkspaceWrite, WorktreePath: "/"}, "/bin/true"},
			{"root_denied", SandboxPolicy{Mode: SandboxModeReadOnly, DeniedReadPaths: []string{"/"}}, "/bin/true"},
			{"nul_in_path", SandboxPolicy{Mode: SandboxModeReadOnly, DeniedReadPaths: []string{"/tmp/bad\x00path"}}, "/bin/true"},
			{"relative_worktree", SandboxPolicy{Mode: SandboxModeWorkspaceWrite, WorktreePath: "rel/wt"}, "/bin/true"},
			{"relative_scratch", SandboxPolicy{Mode: SandboxModeWorkspaceWrite, ScratchDir: "./scratch"}, "/bin/true"},
			{"relative_extra", SandboxPolicy{Mode: SandboxModeWorkspaceWrite, ExtraWritablePaths: []string{"../extra"}}, "/bin/true"},
			{"relative_denied", SandboxPolicy{Mode: SandboxModeReadOnly, DeniedReadPaths: []string{".ssh"}}, "/bin/true"},
		}
		for _, tc := range cases {
			if _, err := BuildBwrapArgs(tc.policy, tc.exe, nil); err == nil {
				t.Errorf("case %s: expected error, got nil", tc.name)
			}
		}
	})
}

func TestBuildSeatbeltProfile(t *testing.T) {
	t.Run("workspace_write_no_network_deterministic", func(t *testing.T) {
		policy := SandboxPolicy{
			Mode:               SandboxModeWorkspaceWrite,
			WorktreePath:       "/tmp/wt",
			ScratchDir:         "/tmp/scratch",
			ExtraWritablePaths: []string{"/tmp/extra"},
			DeniedReadPaths:    []string{"/Users/dev/.ssh", "/Users/dev/.npmrc"},
			AllowNetwork:       false,
		}
		p1, err := BuildSeatbeltProfile(policy)
		if err != nil {
			t.Fatalf("BuildSeatbeltProfile: %v", err)
		}
		p2, err := BuildSeatbeltProfile(policy)
		if err != nil {
			t.Fatalf("BuildSeatbeltProfile second call: %v", err)
		}
		if p1 != p2 {
			t.Fatalf("profile not deterministic:\n%s\nvs\n%s", p1, p2)
		}
		for _, wantLine := range []string{
			`(version 1)`,
			`(allow default)`,
			`(deny file-write*)`,
			`(allow file-write* (literal "/dev/null"))`,
			`(allow file-write* (subpath "/tmp/wt"))`,
			`(allow file-write* (subpath "/tmp/scratch"))`,
			`(allow file-write* (subpath "/tmp/extra"))`,
			`(deny file-read* (subpath "/Users/dev/.ssh"))`,
			`(deny file-write* (subpath "/Users/dev/.ssh"))`,
			`(deny file-read* (subpath "/Users/dev/.npmrc"))`,
			`(deny file-write* (subpath "/Users/dev/.npmrc"))`,
			`(deny network-outbound)`,
		} {
			if !strings.Contains(p1, wantLine+"\n") {
				t.Fatalf("BuildSeatbeltProfile() missing %q:\n%s", wantLine, p1)
			}
		}
	})

	t.Run("expands_symlinks_for_both_writable_and_denied_paths", func(t *testing.T) {
		root := t.TempDir()
		realWt := filepath.Join(root, "real-wt")
		realSec := filepath.Join(root, "real-sec")
		for _, d := range []string{realWt, realSec} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		linkWt := filepath.Join(root, "link-wt")
		linkSec := filepath.Join(root, "link-sec")
		if err := os.Symlink(realWt, linkWt); err != nil {
			t.Fatalf("symlink wt: %v", err)
		}
		if err := os.Symlink(realSec, linkSec); err != nil {
			t.Fatalf("symlink sec: %v", err)
		}
		prof, err := BuildSeatbeltProfile(SandboxPolicy{
			Mode:            SandboxModeWorkspaceWrite,
			WorktreePath:    linkWt,
			DeniedReadPaths: []string{linkSec},
			AllowNetwork:    false,
		})
		if err != nil {
			t.Fatalf("BuildSeatbeltProfile: %v", err)
		}
		for _, wantLine := range []string{
			fmt.Sprintf(`(allow file-write* (subpath "%s"))`, linkWt),
			fmt.Sprintf(`(allow file-write* (subpath "%s"))`, realWt),
			fmt.Sprintf(`(deny file-read* (subpath "%s"))`, linkSec),
			fmt.Sprintf(`(deny file-write* (subpath "%s"))`, linkSec),
			fmt.Sprintf(`(deny file-read* (subpath "%s"))`, realSec),
			fmt.Sprintf(`(deny file-write* (subpath "%s"))`, realSec),
		} {
			if !strings.Contains(prof, wantLine+"\n") {
				t.Fatalf("Seatbelt profile missing %q:\n%s", wantLine, prof)
			}
		}
	})

	t.Run("read_only_allow_network", func(t *testing.T) {
		policy := SandboxPolicy{
			Mode:            SandboxModeReadOnly,
			WorktreePath:    "/tmp/wt",
			DeniedReadPaths: []string{"/Users/dev/.aws"},
			AllowNetwork:    true,
		}
		prof, err := BuildSeatbeltProfile(policy)
		if err != nil {
			t.Fatalf("BuildSeatbeltProfile: %v", err)
		}
		if strings.Contains(prof, `(allow file-write* (subpath "/tmp/wt"))`) {
			t.Fatalf("read_only profile must not allow writes to worktree:\n%s", prof)
		}
		if strings.Contains(prof, `(deny network-outbound)`) {
			t.Fatalf("allow_network=true must not deny network-outbound:\n%s", prof)
		}
		if !strings.Contains(prof, `(deny file-read* (subpath "/Users/dev/.aws"))`) ||
			!strings.Contains(prof, `(deny file-write* (subpath "/Users/dev/.aws"))`) {
			t.Fatalf("missing denied read/write path rules:\n%s", prof)
		}
	})

	t.Run("sentinel_unix_socket_allowed_after_deny_network_outbound_unless_denied", func(t *testing.T) {
		root := t.TempDir()
		realRun := filepath.Join(root, "real-run")
		deniedDir := filepath.Join(root, "denied-dir")
		for _, d := range []string{realRun, deniedDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		linkRun := filepath.Join(root, "link-run")
		if err := os.Symlink(realRun, linkRun); err != nil {
			t.Fatalf("symlink run: %v", err)
		}
		linkSock := filepath.Join(linkRun, "sentinel.sock")
		realSock := filepath.Join(realRun, "sentinel.sock")

		prof, err := BuildSeatbeltProfile(SandboxPolicy{
			Mode:               SandboxModeWorkspaceWrite,
			WorktreePath:       root,
			DeniedReadPaths:    []string{deniedDir},
			AllowNetwork:       false,
			SentinelUnixSocket: linkSock,
		})
		if err != nil {
			t.Fatalf("BuildSeatbeltProfile(sentinel unix socket): %v", err)
		}
		denyIdx := strings.Index(prof, "(deny network-outbound)\n")
		if denyIdx < 0 {
			t.Fatalf("missing (deny network-outbound) in:\n%s", prof)
		}
		for _, sp := range []string{linkSock, realSock} {
			allowRule := fmt.Sprintf("(allow network-outbound (remote unix-socket (path-literal \"%s\")))\n", sp)
			allowIdx := strings.Index(prof, allowRule)
			if allowIdx < 0 {
				t.Fatalf("missing %q in:\n%s", allowRule, prof)
			}
			if allowIdx < denyIdx {
				t.Fatalf("rule %q must appear AFTER (deny network-outbound):\n%s", allowRule, prof)
			}
		}

		// Negative: SentinelUnixSocket overlapping DeniedReadPaths (directly or via symlink) is skipped.
		deniedSock := filepath.Join(deniedDir, "secret.sock")
		symlinkToDenied := filepath.Join(realRun, "evil.sock")
		if err := os.Symlink(deniedSock, symlinkToDenied); err != nil {
			t.Fatalf("symlink evil: %v", err)
		}
		for _, blockedSock := range []string{deniedSock, symlinkToDenied} {
			blockedProf, berr := BuildSeatbeltProfile(SandboxPolicy{
				Mode:               SandboxModeReadOnly,
				DeniedReadPaths:    []string{deniedDir},
				AllowNetwork:       false,
				SentinelUnixSocket: blockedSock,
			})
			if berr != nil {
				t.Fatalf("BuildSeatbeltProfile(%s): %v", blockedSock, berr)
			}
			if strings.Contains(blockedProf, "(allow network-outbound (remote unix-socket") {
				t.Fatalf("denied sentinel socket %q must not emit network-outbound allow rule:\n%s", blockedSock, blockedProf)
			}
		}

		// Boundary: AllowNetwork=true emits neither deny nor redundant unix-socket allow.
		openProf, oerr := BuildSeatbeltProfile(SandboxPolicy{
			Mode:               SandboxModeReadOnly,
			AllowNetwork:       true,
			SentinelUnixSocket: realSock,
		})
		if oerr != nil {
			t.Fatalf("BuildSeatbeltProfile(allow_network=true): %v", oerr)
		}
		if strings.Contains(openProf, "(deny network-outbound)") || strings.Contains(openProf, "(allow network-outbound") {
			t.Fatalf("allow_network=true should not emit network-outbound rules:\n%s", openProf)
		}
	})

	t.Run("rejects_injection_relative_path_and_invalid_mode", func(t *testing.T) {
		if _, err := BuildSeatbeltProfile(SandboxPolicy{Mode: SandboxModeOff}); err == nil {
			t.Fatal("expected error for mode=off")
		}
		if _, err := BuildSeatbeltProfile(SandboxPolicy{
			Mode:            SandboxModeReadOnly,
			DeniedReadPaths: []string{"/tmp/bad\n(allow file-write*)"},
		}); err == nil {
			t.Fatal("expected error for newline injection in path")
		}
		if _, err := BuildSeatbeltProfile(SandboxPolicy{
			Mode:            SandboxModeReadOnly,
			DeniedReadPaths: []string{"relative/secret"},
		}); err == nil {
			t.Fatal("expected error for relative path in Seatbelt profile")
		}
	})
}

func TestPrepareSandboxedCommandSelectionAndFailClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	origProbeBwrap := probeBwrapFn
	origLookPath := lookPathBwrapFn
	origProbeLandlock := probeLandlockFn
	t.Cleanup(func() {
		probeBwrapFn = origProbeBwrap
		lookPathBwrapFn = origLookPath
		probeLandlockFn = origProbeLandlock
	})

	t.Run("mode_off_passes_through", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 0, ErrSandboxUnavailable }
		cmd, err := PrepareSandboxedCommand(SandboxPolicy{Mode: SandboxModeOff, FailIfUnavailable: true}, "/bin/echo", []string{"ok"})
		if err != nil {
			t.Fatalf("PrepareSandboxedCommand(off): %v", err)
		}
		if cmd.Exe != "/bin/echo" || !reflect.DeepEqual(cmd.Args, []string{"ok"}) || cmd.Backend != "" {
			t.Fatalf("unexpected pass-through result: %#v", cmd)
		}
	})

	t.Run("auto_prefers_bwrap_over_landlock", func(t *testing.T) {
		probeBwrapFn = func() bool { return true }
		lookPathBwrapFn = func() (string, error) { return "/usr/bin/bwrap", nil }
		probeLandlockFn = func() (int, error) { return 5, nil }

		cmd, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeReadOnly,
			Backend:           SandboxBackendAuto,
			FailIfUnavailable: true,
			TrampolineExe:     "/usr/bin/ace-lab",
		}, "/bin/echo", []string{"hello"})
		if err != nil {
			t.Fatalf("PrepareSandboxedCommand(auto/bwrap): %v", err)
		}
		if cmd.Backend != SandboxBackendBwrap || cmd.Exe != "/usr/bin/bwrap" {
			t.Fatalf("got backend=%q exe=%q, want bwrap /usr/bin/bwrap", cmd.Backend, cmd.Exe)
		}
	})

	t.Run("auto_falls_back_to_landlock_trampoline", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 5, nil }

		cmd, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			Backend:           SandboxBackendAuto,
			WorktreePath:      "/tmp/wt",
			FailIfUnavailable: true,
			TrampolineExe:     "/usr/bin/ace-lab",
			TrampolineArg:     "__sandbox",
		}, "/bin/sh", []string{"-lc", "echo hi"})
		if err != nil {
			t.Fatalf("PrepareSandboxedCommand(auto/landlock): %v", err)
		}
		if cmd.Backend != SandboxBackendLandlock || cmd.Exe != "/usr/bin/ace-lab" {
			t.Fatalf("got backend=%q exe=%q, want landlock /usr/bin/ace-lab", cmd.Backend, cmd.Exe)
		}
		wantArgs := []string{"__sandbox", "--", "/bin/sh", "-lc", "echo hi"}
		if !reflect.DeepEqual(cmd.Args, wantArgs) {
			t.Fatalf("args = %#v, want %#v", cmd.Args, wantArgs)
		}
		rawPolicy, ok := cmd.ExtraEnv[SandboxPolicyEnvVar]
		if !ok || rawPolicy == "" {
			t.Fatalf("missing %s in ExtraEnv: %#v", SandboxPolicyEnvVar, cmd.ExtraEnv)
		}
		decoded, err := UnmarshalSandboxPolicy(rawPolicy)
		if err != nil {
			t.Fatalf("UnmarshalSandboxPolicy: %v", err)
		}
		if decoded.Mode != SandboxModeWorkspaceWrite || decoded.WorktreePath != "/tmp/wt" {
			t.Fatalf("decoded policy mismatch: %#v", decoded)
		}
	})

	t.Run("fail_closed_when_unavailable_and_fail_if_unavailable_true", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 0, errors.New("enosys") }

		_, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			Backend:           SandboxBackendAuto,
			FailIfUnavailable: true,
			TrampolineExe:     "/usr/bin/ace-lab",
		}, "/bin/sh", []string{"-lc", "echo hi"})
		if !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
		}
	})

	t.Run("fail_closed_when_landlock_missing_trampoline", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 5, nil }

		_, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeReadOnly,
			Backend:           SandboxBackendLandlock,
			FailIfUnavailable: true,
		}, "/bin/sh", []string{"-lc", "echo hi"})
		if !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
		}
	})

	t.Run("pass_through_only_when_fail_if_unavailable_false", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 0, errors.New("enosys") }

		cmd, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			Backend:           SandboxBackendAuto,
			FailIfUnavailable: false,
		}, "/bin/echo", []string{"fallback"})
		if err != nil {
			t.Fatalf("PrepareSandboxedCommand(fail_if_unavailable=false): %v", err)
		}
		if cmd.Exe != "/bin/echo" || !reflect.DeepEqual(cmd.Args, []string{"fallback"}) || cmd.Backend != "" {
			t.Fatalf("unexpected fallback result: %#v", cmd)
		}
	})

	t.Run("seatbelt_on_linux_fails_closed", func(t *testing.T) {
		_, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeReadOnly,
			Backend:           SandboxBackendSeatbelt,
			FailIfUnavailable: true,
		}, "/bin/echo", nil)
		if !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
		}
	})

	t.Run("landlock_abi_lt_4_fails_closed_when_network_denied", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 3, nil }

		_, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			Backend:           SandboxBackendLandlock,
			WorktreePath:      "/var/tmp/wt-abi3",
			AllowNetwork:      false,
			FailIfUnavailable: true,
			TrampolineExe:     "/usr/bin/ace-lab",
		}, "/bin/sh", []string{"-lc", "echo hi"})
		if !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("PrepareSandboxedCommand(ABI=3, allowNet=false, failClosed=true) err = %v, want ErrSandboxUnavailable", err)
		}

		// ApplyLandlockToCurrentProcess directly also fails closed on ABI < 4.
		aerr := ApplyLandlockToCurrentProcess(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			WorktreePath:      "/var/tmp/wt-abi3",
			AllowNetwork:      false,
			FailIfUnavailable: true,
		})
		if !errors.Is(aerr, ErrSandboxUnavailable) {
			t.Fatalf("ApplyLandlockToCurrentProcess(ABI=3) err = %v, want ErrSandboxUnavailable", aerr)
		}

		// Explicit FailIfUnavailable=false still permits Landlock FS isolation on ABI < 4.
		cmd, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			Backend:           SandboxBackendLandlock,
			WorktreePath:      "/var/tmp/wt-abi3",
			AllowNetwork:      false,
			FailIfUnavailable: false,
			TrampolineExe:     "/usr/bin/ace-lab",
		}, "/bin/sh", []string{"-lc", "echo hi"})
		if err != nil || cmd.Backend != SandboxBackendLandlock {
			t.Fatalf("PrepareSandboxedCommand(ABI=3, failClosed=false) = (%#v, %v), want landlock", cmd, err)
		}
	})

	t.Run("landlock_overlaps_fail_closed", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 5, nil }

		linkDir := t.TempDir()
		nixLink := filepath.Join(linkDir, "nix-secret")
		if err := os.Symlink("/nix", nixLink); err != nil {
			t.Fatalf("symlink /nix: %v", err)
		}

		cases := []struct {
			name   string
			policy SandboxPolicy
		}{
			{
				name: "denied_inside_tmp_prefix",
				policy: SandboxPolicy{
					Mode:            SandboxModeWorkspaceWrite,
					Backend:         SandboxBackendLandlock,
					WorktreePath:    "/var/tmp/wt",
					DeniedReadPaths: []string{"/tmp/secret"},
					AllowNetwork:    true,
					TrampolineExe:   "/usr/bin/ace-lab",
				},
			},
			{
				name: "denied_inside_nix_prefix",
				policy: SandboxPolicy{
					Mode:            SandboxModeWorkspaceWrite,
					Backend:         SandboxBackendLandlock,
					WorktreePath:    "/var/tmp/wt",
					DeniedReadPaths: []string{"/nix/store/secret"},
					AllowNetwork:    true,
					TrampolineExe:   "/usr/bin/ace-lab",
				},
			},
			{
				name: "denied_symlink_pointing_to_nix",
				policy: SandboxPolicy{
					Mode:            SandboxModeWorkspaceWrite,
					Backend:         SandboxBackendLandlock,
					WorktreePath:    "/var/tmp/wt",
					DeniedReadPaths: []string{nixLink},
					AllowNetwork:    true,
					TrampolineExe:   "/usr/bin/ace-lab",
				},
			},
			{
				name: "denied_inside_worktree",
				policy: SandboxPolicy{
					Mode:            SandboxModeWorkspaceWrite,
					Backend:         SandboxBackendLandlock,
					WorktreePath:    "/var/tmp/wt",
					DeniedReadPaths: []string{"/var/tmp/wt/.env"},
					AllowNetwork:    true,
					TrampolineExe:   "/usr/bin/ace-lab",
				},
			},
			{
				name: "worktree_inside_denied_bidirectional",
				policy: SandboxPolicy{
					Mode:            SandboxModeWorkspaceWrite,
					Backend:         SandboxBackendLandlock,
					WorktreePath:    "/var/tmp/secret/sub/wt",
					DeniedReadPaths: []string{"/var/tmp/secret"},
					AllowNetwork:    true,
					TrampolineExe:   "/usr/bin/ace-lab",
				},
			},
			{
				name: "proc_parent_denied_overlaps_proc_self",
				policy: SandboxPolicy{
					Mode:            SandboxModeReadOnly,
					Backend:         SandboxBackendLandlock,
					DeniedReadPaths: []string{"/proc"},
					AllowNetwork:    true,
					TrampolineExe:   "/usr/bin/ace-lab",
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := PrepareSandboxedCommand(tc.policy, "/bin/true", nil); !errors.Is(err, ErrSandboxUnavailable) {
					t.Fatalf("PrepareSandboxedCommand(%s) err = %v, want ErrSandboxUnavailable", tc.name, err)
				}
				if err := ApplyLandlockToCurrentProcess(tc.policy); !errors.Is(err, ErrSandboxUnavailable) {
					t.Fatalf("ApplyLandlockToCurrentProcess(%s) err = %v, want ErrSandboxUnavailable", tc.name, err)
				}
			})
		}
	})

	t.Run("sentinel_env_propagated_without_serializing_into_policy_json", func(t *testing.T) {
		probeBwrapFn = func() bool { return false }
		probeLandlockFn = func() (int, error) { return 5, nil }
		cmd, err := PrepareSandboxedCommand(SandboxPolicy{
			Mode:              SandboxModeWorkspaceWrite,
			Backend:           SandboxBackendLandlock,
			WorktreePath:      "/var/tmp/wt-sent",
			AllowNetwork:      true,
			FailIfUnavailable: true,
			TrampolineExe:     "/usr/bin/ace-lab",
			SentinelEnv: map[string]string{
				"API_TOKEN":   "ace_sentinel_deadbeef",
				"HTTPS_PROXY": "http://127.0.0.1:9999",
			},
		}, "/bin/true", nil)
		if err != nil {
			t.Fatalf("PrepareSandboxedCommand: %v", err)
		}
		if cmd.ExtraEnv["API_TOKEN"] != "ace_sentinel_deadbeef" || cmd.ExtraEnv["HTTPS_PROXY"] != "http://127.0.0.1:9999" {
			t.Fatalf("ExtraEnv missing sentinel env: %#v", cmd.ExtraEnv)
		}
		if strings.Contains(cmd.ExtraEnv[SandboxPolicyEnvVar], "ace_sentinel_deadbeef") {
			t.Fatalf("SentinelEnv must not be serialized into %s", SandboxPolicyEnvVar)
		}
	})
}

func TestProbeBwrapAvailableCaching(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	origExec := probeBwrapExecFn
	resetBwrapProbeCacheForTest()
	t.Cleanup(func() {
		probeBwrapExecFn = origExec
		resetBwrapProbeCacheForTest()
	})

	var calls atomic.Int64
	probeBwrapExecFn = func() bool {
		calls.Add(1)
		return true
	}

	var wg sync.WaitGroup
	results := make([]bool, 16)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = ProbeBwrapAvailable()
		}(i)
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("probeBwrapExecFn called %d times, want 1 (sync.Once cache)", calls.Load())
	}
	for i, r := range results {
		if !r {
			t.Fatalf("results[%d] = false, want true", i)
		}
	}
}

func TestLandlockPrefixOverlapsBidirectionalAndProcSelf(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	if slices.Contains(landlockSafeSystemPrefixes, "/proc") {
		t.Fatal("landlockSafeSystemPrefixes must not include blanket /proc")
	}
	if !slices.Contains(landlockSafeSystemPrefixes, "/proc/self") {
		t.Fatal("landlockSafeSystemPrefixes must include /proc/self")
	}

	cases := []struct {
		a, b string
		want bool
	}{
		{"/tmp", "/tmp/secret", true},
		{"/tmp/work", "/tmp", true},
		{"/tmp", "/tmp", true},
		{"/tmp", "/tmp2", false},
		{"/tmp2", "/tmp", false},
		{"/var/tmp/wt", "/var/tmp/wt/.env", true},
		{"/var/tmp/wt/.env", "/var/tmp/wt", true},
		{"/var/tmp/wt", "/var/tmp/wt2", false},
	}
	for _, tc := range cases {
		if got := pathsOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("pathsOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

type landlockProbeReport struct {
	AllowedReadOK      bool   `json:"allowed_read_ok"`
	AllowedReadContent string `json:"allowed_read_content"`
	AllowedWriteOK     bool   `json:"allowed_write_ok"`
	OutsideWriteErr    string `json:"outside_write_err"`
	DeniedReadErr      string `json:"denied_read_err"`
	NetConnectErr      string `json:"net_connect_err"`
	ProcSelfReadOK     bool   `json:"proc_self_read_ok"`
	OtherProcReadErr   string `json:"other_proc_read_err"`
}

// TestLandlockHelperProcess is invoked as a subprocess trampoline by TestLandlockSubprocessEnforcement.
func TestLandlockHelperProcess(t *testing.T) {
	if os.Getenv("ACE_LAB_LANDLOCK_TEST_HELPER") != "1" {
		return
	}
	policy, found, err := DecodeSandboxPolicyFromEnv(os.LookupEnv)
	if err != nil || !found {
		t.Fatalf("DecodeSandboxPolicyFromEnv: found=%v err=%v", found, err)
	}
	if err := ApplyLandlockToCurrentProcess(policy); err != nil {
		t.Fatalf("ApplyLandlockToCurrentProcess: %v", err)
	}

	args := flag.Args()
	if len(args) < 5 {
		t.Fatalf("expected 5 probe paths after --, got %#v", args)
	}
	// args[0] is dummy exe name passed to PrepareSandboxedCommand; args[1..5] are test targets.
	allowedReadPath := args[1]
	allowedWritePath := args[2]
	outsideWritePath := args[3]
	deniedReadPath := args[4]
	tcpAddr := ""
	if len(args) >= 6 {
		tcpAddr = args[5]
	}

	var rep landlockProbeReport
	if data, rerr := os.ReadFile(allowedReadPath); rerr == nil {
		rep.AllowedReadOK = true
		rep.AllowedReadContent = string(data)
	}
	if werr := os.WriteFile(allowedWritePath, []byte("written-inside-wt"), 0o644); werr == nil {
		rep.AllowedWriteOK = true
	}
	if werr := os.WriteFile(outsideWritePath, []byte("escape"), 0o644); werr != nil {
		rep.OutsideWriteErr = werr.Error()
	}
	if _, rerr := os.ReadFile(deniedReadPath); rerr != nil {
		rep.DeniedReadErr = rerr.Error()
	}
	if _, rerr := os.ReadFile("/proc/self/stat"); rerr == nil {
		rep.ProcSelfReadOK = true
	}
	if _, rerr := os.ReadFile(fmt.Sprintf("/proc/%d/environ", os.Getppid())); rerr != nil {
		rep.OtherProcReadErr = rerr.Error()
	}
	if tcpAddr != "" {
		conn, derr := net.Dial("tcp", tcpAddr)
		if derr != nil {
			rep.NetConnectErr = derr.Error()
		} else {
			if cerr := conn.Close(); cerr != nil {
				rep.NetConnectErr = cerr.Error()
			}
		}
	}

	enc, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	fmt.Printf("LANDLOCK_REPORT=%s\n", string(enc))
}

func nonTmpLandlockTestDir(t *testing.T) string {
	t.Helper()
	td := t.TempDir()
	if !prefixOverlapsDenied("/tmp", []string{td}) {
		return td
	}
	dir, err := os.MkdirTemp("/var/tmp", "ace-landlock-*")
	if err != nil {
		t.Fatalf("mkdirtemp /var/tmp: %v", err)
	}
	t.Cleanup(func() {
		if rerr := os.RemoveAll(dir); rerr != nil {
			t.Errorf("cleanup %s: %v", dir, rerr)
		}
	})
	return dir
}

func TestLandlockSubprocessEnforcement(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	abi, err := ProbeLandlockABI()
	if err != nil || abi <= 0 {
		// Kernel lacks Landlock; verify ApplyLandlockToCurrentProcess reports ErrSandboxUnavailable.
		aerr := ApplyLandlockToCurrentProcess(SandboxPolicy{Mode: SandboxModeReadOnly})
		if !errors.Is(aerr, ErrSandboxUnavailable) {
			t.Fatalf("ApplyLandlockToCurrentProcess on unsupported kernel = %v, want ErrSandboxUnavailable", aerr)
		}
		return
	}

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	runHelper := func(t *testing.T, mode SandboxMode, allowNet bool) (landlockProbeReport, string, string, *atomic.Int64) {
		t.Helper()
		root := nonTmpLandlockTestDir(t)
		wt := filepath.Join(root, "worktree")
		outside := filepath.Join(root, "outside")
		deniedDir := filepath.Join(root, "fake_home", ".ssh")
		for _, d := range []string{wt, outside, deniedDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		allowedRead := filepath.Join(wt, "allowed.txt")
		allowedWrite := filepath.Join(wt, "created.txt")
		outsideWrite := filepath.Join(outside, "escape.txt")
		deniedRead := filepath.Join(deniedDir, "id_rsa")
		if err := os.WriteFile(allowedRead, []byte("ok-data"), 0o644); err != nil {
			t.Fatalf("write allowedRead: %v", err)
		}
		if err := os.WriteFile(deniedRead, []byte("PRIVATE-KEY-SECRET"), 0o600); err != nil {
			t.Fatalf("write deniedRead: %v", err)
		}

		var tcpHits atomic.Int64
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp: %v", err)
		}
		defer func() {
			if cerr := ln.Close(); cerr != nil {
				t.Errorf("close listener: %v", cerr)
			}
		}()
		go func() {
			for {
				conn, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				tcpHits.Add(1)
				if cerr := conn.Close(); cerr != nil {
					return
				}
			}
		}()

		policy := SandboxPolicy{
			Mode:              mode,
			Backend:           SandboxBackendLandlock,
			WorktreePath:      wt,
			DeniedReadPaths:   []string{deniedDir},
			AllowNetwork:      allowNet,
			FailIfUnavailable: true,
			TrampolineExe:     selfExe,
			TrampolineArg:     "-test.run=^TestLandlockHelperProcess$",
		}
		prepared, err := PrepareSandboxedCommand(policy, "probe", []string{
			allowedRead,
			allowedWrite,
			outsideWrite,
			deniedRead,
			ln.Addr().String(),
		})
		if err != nil {
			t.Fatalf("PrepareSandboxedCommand: %v", err)
		}
		if prepared.Backend != SandboxBackendLandlock {
			t.Fatalf("prepared.Backend = %q, want landlock", prepared.Backend)
		}

		cmd := exec.Command(prepared.Exe, prepared.Args...)
		env := append(os.Environ(), "ACE_LAB_LANDLOCK_TEST_HELPER=1")
		for k, v := range prepared.ExtraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("landlock helper failed: %v\noutput:\n%s", err, string(out))
		}
		var rep landlockProbeReport
		foundLine := false
		for _, line := range strings.Split(string(out), "\n") {
			if payload, ok := strings.CutPrefix(line, "LANDLOCK_REPORT="); ok {
				if jerr := json.Unmarshal([]byte(payload), &rep); jerr != nil {
					t.Fatalf("unmarshal report: %v (line=%q)", jerr, line)
				}
				foundLine = true
				break
			}
		}
		if !foundLine {
			t.Fatalf("LANDLOCK_REPORT missing from output:\n%s", string(out))
		}
		return rep, allowedWrite, outsideWrite, &tcpHits
	}

	t.Run("workspace_write_enforces_fs_and_net_boundaries", func(t *testing.T) {
		allowNet := abi < 4
		rep, allowedWrite, outsideWrite, tcpHits := runHelper(t, SandboxModeWorkspaceWrite, allowNet)
		if !rep.AllowedReadOK || rep.AllowedReadContent != "ok-data" {
			t.Fatalf("expected allowed worktree read to succeed, got %#v", rep)
		}
		if !rep.AllowedWriteOK {
			t.Fatalf("expected allowed worktree write to succeed, got %#v", rep)
		}
		if data, err := os.ReadFile(allowedWrite); err != nil || string(data) != "written-inside-wt" {
			t.Fatalf("expected worktree file written, err=%v data=%q", err, string(data))
		}
		if rep.OutsideWriteErr == "" {
			t.Fatalf("expected outside worktree write to be denied by Landlock, got %#v", rep)
		}
		if _, err := os.Stat(outsideWrite); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("S9: outsideWrite file must not exist, stat err=%v", err)
		}
		if rep.DeniedReadErr == "" {
			t.Fatalf("expected denied secret read to be blocked by Landlock, got %#v", rep)
		}
		if !rep.ProcSelfReadOK {
			t.Fatalf("expected /proc/self/stat read to succeed, got %#v", rep)
		}
		if rep.OtherProcReadErr == "" {
			t.Fatalf("expected /proc/<ppid>/environ read to be blocked by Landlock, got %#v", rep)
		}
		if abi >= 4 {
			if rep.NetConnectErr == "" {
				t.Fatalf("expected outbound TCP connect blocked under Landlock ABI %d, got %#v", abi, rep)
			}
			if tcpHits.Load() != 0 {
				t.Fatalf("S9: expected 0 TCP connections on blocked network, got %d", tcpHits.Load())
			}
		}
	})

	t.Run("read_only_blocks_all_writes_including_worktree", func(t *testing.T) {
		rep, allowedWrite, outsideWrite, _ := runHelper(t, SandboxModeReadOnly, true)
		if !rep.AllowedReadOK || rep.AllowedReadContent != "ok-data" {
			t.Fatalf("expected worktree read to succeed in read_only mode, got %#v", rep)
		}
		if rep.AllowedWriteOK {
			t.Fatalf("expected worktree write blocked in read_only mode, got %#v", rep)
		}
		if _, err := os.Stat(allowedWrite); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("S9: allowedWrite must not exist in read_only mode, stat err=%v", err)
		}
		if _, err := os.Stat(outsideWrite); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("S9: outsideWrite must not exist in read_only mode, stat err=%v", err)
		}
		if rep.DeniedReadErr == "" {
			t.Fatalf("expected denied secret read to be blocked in read_only mode, got %#v", rep)
		}
	})
}

func TestSentinelProxyAllowedAndDisallowedHosts(t *testing.T) {
	const realSecret = "real-top-secret-token-xyz987"

	var allowedHits atomic.Int64
	var gotAuthHeader, gotQuery, gotBody string
	allowedUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedHits.Add(1)
		gotAuthHeader = r.Header.Get("Authorization")
		gotQuery = r.URL.RawQuery
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read err", http.StatusInternalServerError)
			return
		}
		gotBody = string(raw)
		w.Header().Set("X-Upstream", "ok")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("upstream-ok")); err != nil {
			return
		}
	}))
	defer allowedUpstream.Close()

	var disallowedHits atomic.Int64
	disallowedUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		disallowedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer disallowedUpstream.Close()

	allowedURL, err := url.Parse(allowedUpstream.URL)
	if err != nil {
		t.Fatalf("parse allowed url: %v", err)
	}
	_, allowedPort, err := net.SplitHostPort(allowedURL.Host)
	if err != nil {
		t.Fatalf("split allowed hostport: %v", err)
	}
	disallowedURL, err := url.Parse(disallowedUpstream.URL)
	if err != nil {
		t.Fatalf("parse disallowed url: %v", err)
	}
	_, disallowedPort, err := net.SplitHostPort(disallowedURL.Host)
	if err != nil {
		t.Fatalf("split disallowed hostport: %v", err)
	}

	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dead port: %v", err)
	}
	_, deadPort, err := net.SplitHostPort(deadLn.Addr().String())
	if err != nil {
		t.Fatalf("split dead port: %v", err)
	}
	if err := deadLn.Close(); err != nil {
		t.Fatalf("close dead port: %v", err)
	}

	// Allow explicit "LOCALHOST:<allowedPort>" and "localhost:<deadPort>" (case-insensitive check)
	// while sending disallowed traffic to "127.0.0.1:<disallowedPort>" or "localhost:<disallowedPort>".
	proxy, err := StartSentinelProxy([]CredentialMaskSpec{
		{
			EnvVar:       "API_TOKEN",
			AllowedHosts: []string{"LOCALHOST:" + allowedPort, "localhost:" + deadPort},
			RealValue:    realSecret,
		},
	}, SentinelProxyOptions{
		AllowLoopbackForTests:      true,
		AllowPlaintextHTTPForTests: true,
	})
	if err != nil {
		t.Fatalf("StartSentinelProxy: %v", err)
	}
	defer func() {
		if cerr := proxy.Close(); cerr != nil {
			t.Errorf("proxy.Close: %v", cerr)
		}
	}()

	childEnv := proxy.ChildEnvMap()
	sentinel := childEnv["API_TOKEN"]
	if !strings.HasPrefix(sentinel, "ace_sentinel_") || len(sentinel) != len("ace_sentinel_")+32 {
		t.Fatalf("sentinel = %q, want ace_sentinel_ + 32 hex chars", sentinel)
	}
	if strings.Contains(sentinel, realSecret) {
		t.Fatal("sentinel leaked real secret")
	}
	if childEnv["HTTP_PROXY"] != proxy.Addr() || childEnv["HTTPS_PROXY"] != proxy.Addr() {
		t.Fatalf("unexpected proxy env: %#v", childEnv)
	}

	proxyURL, err := url.Parse(proxy.Addr())
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}

	// Positive: allowed host (localhost:<allowedPort>, different case) substitutes sentinel in header, URL, body.
	reqURL := fmt.Sprintf("http://LocalHost:%s/v1/echo?token=%s", allowedPort, sentinel)
	req, err := http.NewRequest(http.MethodPost, reqURL, bytes.NewBufferString(`{"key":"`+sentinel+`"}`))
	if err != nil {
		t.Fatalf("new allowed req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+sentinel)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("allowed request failed: %v", err)
	}
	respBody, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); err != nil || cerr != nil {
		t.Fatalf("read/close allowed resp: err=%v cerr=%v", err, cerr)
	}
	if resp.StatusCode != http.StatusOK || string(respBody) != "upstream-ok" {
		t.Fatalf("allowed resp status=%d body=%q", resp.StatusCode, string(respBody))
	}
	if allowedHits.Load() != 1 {
		t.Fatalf("allowedHits = %d, want 1", allowedHits.Load())
	}
	if gotAuthHeader != "Bearer "+realSecret {
		t.Fatalf("upstream auth header = %q, want Bearer <realSecret>", gotAuthHeader)
	}
	if gotQuery != "token="+realSecret {
		t.Fatalf("upstream query = %q, want token=<realSecret>", gotQuery)
	}
	if gotBody != `{"key":"`+realSecret+`"}` {
		t.Fatalf("upstream body = %q, want substituted realSecret", gotBody)
	}

	// Negative: disallowed host/port (including requests WITHOUT any sentinel!) is rejected with 403 and 0 hits.
	for _, tc := range []struct {
		name   string
		url    string
		header string
		body   string
	}{
		{"in_header", fmt.Sprintf("http://127.0.0.1:%s/v1/leak", disallowedPort), "Bearer " + sentinel, ""},
		{"in_query", fmt.Sprintf("http://127.0.0.1:%s/v1/leak?k=%s", disallowedPort, sentinel), "", ""},
		{"in_body", fmt.Sprintf("http://127.0.0.1:%s/v1/leak", disallowedPort), "", "secret=" + sentinel},
		{"no_sentinel_ssrf", fmt.Sprintf("http://127.0.0.1:%s/v1/ssrf", disallowedPort), "", ""},
		{"wrong_port_same_host", fmt.Sprintf("http://localhost:%s/v1/wrong-port", disallowedPort), "Bearer " + sentinel, ""},
	} {
		t.Run("disallowed_"+tc.name, func(t *testing.T) {
			dreq, derr := http.NewRequest(http.MethodPost, tc.url, strings.NewReader(tc.body))
			if derr != nil {
				t.Fatalf("new disallowed req: %v", derr)
			}
			if tc.header != "" {
				dreq.Header.Set("Authorization", tc.header)
			}
			dresp, derr := client.Do(dreq)
			if derr != nil {
				t.Fatalf("disallowed req transport err: %v", derr)
			}
			dbody, rerr := io.ReadAll(dresp.Body)
			if cerr := dresp.Body.Close(); rerr != nil || cerr != nil {
				t.Fatalf("read/close disallowed resp: rerr=%v cerr=%v", rerr, cerr)
			}
			if dresp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 Forbidden (body=%q)", dresp.StatusCode, string(dbody))
			}
			if strings.Contains(string(dbody), realSecret) || strings.Contains(string(dbody), sentinel) {
				t.Fatalf("error response leaked secret or sentinel: %q", string(dbody))
			}
		})
	}
	if disallowedHits.Load() != 0 {
		t.Fatalf("S9: disallowed upstream received %d requests, want 0", disallowedHits.Load())
	}

	// Negative: upstream dial failure never leaks RealValue or sentinel in error response.
	failReq, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://localhost:%s/dead?k=%s", deadPort, sentinel), nil)
	if err != nil {
		t.Fatalf("new fail req: %v", err)
	}
	failResp, err := client.Do(failReq)
	if err != nil {
		t.Fatalf("fail req error: %v", err)
	}
	failBody, err := io.ReadAll(failResp.Body)
	if cerr := failResp.Body.Close(); err != nil || cerr != nil {
		t.Fatalf("read/close fail resp: err=%v cerr=%v", err, cerr)
	}
	if failResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("dead upstream status = %d, want 502", failResp.StatusCode)
	}
	if strings.Contains(string(failBody), realSecret) || strings.Contains(string(failBody), sentinel) {
		t.Fatalf("502 error response leaked secret or sentinel: %q", string(failBody))
	}

	// Negative: CONNECT tunneling is denied.
	connectReq, err := http.NewRequest(http.MethodConnect, proxy.Addr(), nil)
	if err != nil {
		t.Fatalf("new connect req: %v", err)
	}
	connectReq.Host = "localhost:443"
	rawClient := &http.Client{}
	connectResp, err := rawClient.Do(connectReq)
	if err != nil {
		t.Fatalf("connect req: %v", err)
	}
	if cerr := connectResp.Body.Close(); cerr != nil {
		t.Fatalf("close connect resp: %v", cerr)
	}
	if connectResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("CONNECT status = %d, want 405", connectResp.StatusCode)
	}

	// Negative: invalid specs fail closed without leaking RealValue.
	invalidSpecs := [][]CredentialMaskSpec{
		{{EnvVar: "", AllowedHosts: []string{"example.com"}, RealValue: realSecret}},
		{{EnvVar: "BAD=NAME", AllowedHosts: []string{"example.com"}, RealValue: realSecret}},
		{{EnvVar: "TOK", AllowedHosts: nil, RealValue: realSecret}},
		{{EnvVar: "TOK", AllowedHosts: []string{"example.com"}, RealValue: ""}},
		{
			{EnvVar: "DUP", AllowedHosts: []string{"a.example"}, RealValue: realSecret},
			{EnvVar: "DUP", AllowedHosts: []string{"b.example"}, RealValue: realSecret},
		},
	}
	for i, sp := range invalidSpecs {
		if p, serr := StartSentinelProxy(sp); serr == nil {
			if cerr := p.Close(); cerr != nil {
				t.Errorf("close unexpected proxy: %v", cerr)
			}
			t.Errorf("invalid spec[%d]: expected error, got nil", i)
		} else if strings.Contains(serr.Error(), realSecret) {
			t.Errorf("invalid spec[%d] error leaked real secret: %v", i, serr)
		}
	}
}

func TestSentinelUnixProxy(t *testing.T) {
	const realSecret = "unix-socket-secret-777"
	var seenHeader string
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		seenHeader = r.Header.Get("X-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	sockPath := filepath.Join(t.TempDir(), "sentinel.sock")
	proxy, err := StartSentinelUnixProxy(sockPath, []CredentialMaskSpec{
		{
			EnvVar:       "UNIX_TOKEN",
			AllowedHosts: []string{u.Host},
			RealValue:    realSecret,
		},
	}, SentinelProxyOptions{
		AllowLoopbackForTests:      true,
		AllowPlaintextHTTPForTests: true,
	})
	if err != nil {
		t.Fatalf("StartSentinelUnixProxy: %v", err)
	}
	sentinel := proxy.ChildEnvMap()["UNIX_TOKEN"]

	unixClient := &http.Client{
		Transport: &http.Transport{
			Dial: func(_, _ string) (net.Conn, error) {
				return net.Dial("unix", sockPath)
			},
		},
	}

	req, err := http.NewRequest(http.MethodGet, "http://"+u.Host+"/check", nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	req.Header.Set("X-Secret", sentinel)
	resp, err := unixClient.Do(req)
	if err != nil {
		t.Fatalf("unix proxy req: %v", err)
	}
	if cerr := resp.Body.Close(); cerr != nil {
		t.Fatalf("close unix resp: %v", cerr)
	}
	if resp.StatusCode != http.StatusOK || seenHeader != realSecret || hits.Load() != 1 {
		t.Fatalf("unix proxy got status=%d header=%q hits=%d", resp.StatusCode, seenHeader, hits.Load())
	}

	if err := proxy.Close(); err != nil {
		t.Fatalf("proxy.Close: %v", err)
	}
	if _, err := os.Stat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unix socket removed on Close, stat err=%v", err)
	}
}

func TestSentinelProxySecurityHardening(t *testing.T) {
	t.Run("rejects_plaintext_http_by_default", func(t *testing.T) {
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		u, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatalf("parse upstream: %v", err)
		}

		// Default options: AllowPlaintextHTTPForTests=false, AllowLoopbackForTests=true.
		proxy, err := StartSentinelProxy([]CredentialMaskSpec{
			{EnvVar: "TOK", AllowedHosts: []string{u.Host}, RealValue: "real-https-only"},
		}, SentinelProxyOptions{AllowLoopbackForTests: true})
		if err != nil {
			t.Fatalf("StartSentinelProxy: %v", err)
		}
		defer func() {
			if cerr := proxy.Close(); cerr != nil {
				t.Errorf("proxy.Close: %v", cerr)
			}
		}()

		proxyURL, err := url.Parse(proxy.Addr())
		if err != nil {
			t.Fatalf("parse proxy addr: %v", err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
		req, err := http.NewRequest(http.MethodGet, "http://"+u.Host+"/downgrade", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+proxy.ChildEnvMap()["TOK"])
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do req: %v", err)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close resp: %v", cerr)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("plaintext http status = %d, want 403 Forbidden", resp.StatusCode)
		}
		if hits.Load() != 0 {
			t.Fatalf("S9: plaintext upstream received %d hits, want 0", hits.Load())
		}
	})

	t.Run("ssrf_blocks_loopback_and_non_public_ips_by_default", func(t *testing.T) {
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		u, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatalf("parse upstream: %v", err)
		}

		// AllowPlaintextHTTPForTests=true, but AllowLoopbackForTests=false (production SSRF guard).
		proxy, err := StartSentinelProxy([]CredentialMaskSpec{
			{EnvVar: "TOK", AllowedHosts: []string{u.Host}, RealValue: "real-secret"},
		}, SentinelProxyOptions{AllowPlaintextHTTPForTests: true})
		if err != nil {
			t.Fatalf("StartSentinelProxy: %v", err)
		}
		defer func() {
			if cerr := proxy.Close(); cerr != nil {
				t.Errorf("proxy.Close: %v", cerr)
			}
		}()

		proxyURL, err := url.Parse(proxy.Addr())
		if err != nil {
			t.Fatalf("parse proxy addr: %v", err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
		req, err := http.NewRequest(http.MethodGet, "http://"+u.Host+"/ssrf", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do req: %v", err)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			t.Fatalf("close resp: %v", cerr)
		}
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("SSRF loopback dial status = %d, want 502", resp.StatusCode)
		}
		if hits.Load() != 0 {
			t.Fatalf("S9: SSRF loopback upstream received %d hits, want 0", hits.Load())
		}

		ipCases := []struct {
			addr          string
			allowLoopback bool
			wantBlocked   bool
		}{
			{"127.0.0.1", false, true},
			{"127.0.0.1", true, false},
			{"::1", false, true},
			{"::1", true, false},
			{"::ffff:127.0.0.1", false, true},
			{"::ffff:10.0.0.1", true, true},
			{"10.0.0.1", true, true},
			{"172.16.0.1", true, true},
			{"192.168.1.10", true, true},
			{"169.254.169.254", true, true},
			{"100.64.0.1", true, true},
			{"0.0.0.0", true, true},
			{"0.0.0.1", true, true},
			{"224.0.0.1", true, true},
			{"fc00::1", true, true},
			{"fd12:3456::1", true, true},
			{"fe80::1", true, true},
			{"1.1.1.1", false, false},
			{"8.8.8.8", false, false},
			{"2606:4700:4700::1111", false, false},
		}
		for _, tc := range ipCases {
			ip := netip.MustParseAddr(tc.addr)
			if got := isBlockedSentinelIP(ip, tc.allowLoopback); got != tc.wantBlocked {
				t.Errorf("isBlockedSentinelIP(%s, allowLoopback=%v) = %v, want %v", tc.addr, tc.allowLoopback, got, tc.wantBlocked)
			}
		}
	})

	t.Run("host_port_matching_never_strips_port_blindly", func(t *testing.T) {
		defaultRule, err := parseAllowedHostRule("api.example.com")
		if err != nil {
			t.Fatalf("parse defaultRule: %v", err)
		}
		if !defaultRule.matches("api.example.com", "443", "https") {
			t.Fatal("host-only rule must match default HTTPS port 443")
		}
		if defaultRule.matches("api.example.com", "8443", "https") {
			t.Fatal("host-only rule must NOT match non-default HTTPS port 8443")
		}

		portRule, err := parseAllowedHostRule("api.example.com:8443")
		if err != nil {
			t.Fatalf("parse portRule: %v", err)
		}
		if !portRule.matches("api.example.com", "8443", "https") {
			t.Fatal("explicit host:port rule must match 8443")
		}
		if portRule.matches("api.example.com", "443", "https") {
			t.Fatal("explicit host:port rule must NOT match 443")
		}
	})

	t.Run("scrubs_echoed_secret_in_response_headers_and_chunked_body", func(t *testing.T) {
		const realSecret = "ULTRA-SECRET-ECHO-TOKEN-987654"
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			w.Header().Set("X-Echo-Auth", auth)
			w.Header().Set("X-Multi", "prefix-"+realSecret+"-suffix")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			// Split realSecret across multiple flushed chunks to verify sliding-window scrubbing.
			parts := []string{"body-start:", realSecret[:10], realSecret[10:20], realSecret[20:], ":body-end"}
			for _, part := range parts {
				if _, werr := io.WriteString(w, part); werr != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer upstream.Close()
		u, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatalf("parse upstream: %v", err)
		}

		proxy, err := StartSentinelProxy([]CredentialMaskSpec{
			{EnvVar: "ECHO_TOK", AllowedHosts: []string{u.Host}, RealValue: realSecret},
		}, SentinelProxyOptions{
			AllowLoopbackForTests:      true,
			AllowPlaintextHTTPForTests: true,
		})
		if err != nil {
			t.Fatalf("StartSentinelProxy: %v", err)
		}
		defer func() {
			if cerr := proxy.Close(); cerr != nil {
				t.Errorf("proxy.Close: %v", cerr)
			}
		}()

		sentinel := proxy.ChildEnvMap()["ECHO_TOK"]
		proxyURL, err := url.Parse(proxy.Addr())
		if err != nil {
			t.Fatalf("parse proxy url: %v", err)
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
		req, err := http.NewRequest(http.MethodGet, "http://"+u.Host+"/echo", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+sentinel)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("do echo req: %v", err)
		}
		rawBody, rerr := io.ReadAll(resp.Body)
		if cerr := resp.Body.Close(); rerr != nil || cerr != nil {
			t.Fatalf("read/close echo resp: rerr=%v cerr=%v", rerr, cerr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get("X-Echo-Auth"); got != "Bearer "+sentinel {
			t.Fatalf("X-Echo-Auth = %q, want %q", got, "Bearer "+sentinel)
		}
		if got := resp.Header.Get("X-Multi"); got != "prefix-"+sentinel+"-suffix" {
			t.Fatalf("X-Multi = %q, want scrubbed sentinel", got)
		}
		if strings.Contains(string(rawBody), realSecret) {
			t.Fatalf("response body leaked real secret: %q", string(rawBody))
		}
		wantBody := "body-start:" + sentinel + ":body-end"
		if string(rawBody) != wantBody {
			t.Fatalf("response body = %q, want %q", string(rawBody), wantBody)
		}
	})

	t.Run("close_cancels_in_flight_slow_upstream_request_promptly", func(t *testing.T) {
		upstreamEntered := make(chan struct{})
		upstreamCanceled := make(chan struct{})
		releaseUpstream := make(chan struct{})
		var enterOnce sync.Once
		var cancelOnce sync.Once

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enterOnce.Do(func() { close(upstreamEntered) })
			select {
			case <-r.Context().Done():
				cancelOnce.Do(func() { close(upstreamCanceled) })
			case <-releaseUpstream:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer func() {
			close(releaseUpstream)
			upstream.Close()
		}()

		u, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatalf("parse upstream: %v", err)
		}

		proxy, err := StartSentinelProxy([]CredentialMaskSpec{
			{EnvVar: "SLOW_TOK", AllowedHosts: []string{u.Host}, RealValue: "slow-secret-value"},
		}, SentinelProxyOptions{
			AllowLoopbackForTests:      true,
			AllowPlaintextHTTPForTests: true,
		})
		if err != nil {
			t.Fatalf("StartSentinelProxy: %v", err)
		}
		defer func() {
			if cerr := proxy.Close(); cerr != nil {
				t.Errorf("proxy.Close: %v", cerr)
			}
		}()

		proxyURL, err := url.Parse(proxy.Addr())
		if err != nil {
			t.Fatalf("parse proxy url: %v", err)
		}
		tr := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr}

		req, err := http.NewRequest(http.MethodGet, "http://"+u.Host+"/slow", nil)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+proxy.ChildEnvMap()["SLOW_TOK"])

		type clientResult struct {
			statusCode int
			err        error
		}
		clientResCh := make(chan clientResult, 1)
		go func() {
			resp, derr := client.Do(req)
			statusCode := 0
			if resp != nil {
				statusCode = resp.StatusCode
				if cerr := resp.Body.Close(); cerr != nil && derr == nil {
					derr = cerr
				}
			}
			clientResCh <- clientResult{statusCode: statusCode, err: derr}
		}()

		enterTimer := time.NewTimer(5 * time.Second)
		defer enterTimer.Stop()
		select {
		case <-upstreamEntered:
		case res := <-clientResCh:
			t.Fatalf("client exited before reaching upstream: status=%d err=%v", res.statusCode, res.err)
		case <-enterTimer.C:
			t.Fatal("timed out waiting for upstream handler entry")
		}

		if cerr := proxy.Close(); cerr != nil {
			t.Fatalf("proxy.Close: %v", cerr)
		}

		abortTimer := time.NewTimer(3 * time.Second)
		defer abortTimer.Stop()
		select {
		case <-upstreamCanceled:
		case <-abortTimer.C:
			t.Fatal("proxy.Close did not cancel in-flight upstream request promptly")
		}

		select {
		case res := <-clientResCh:
			if res.err == nil && res.statusCode != http.StatusBadGateway {
				t.Fatalf("expected in-flight client request to fail or return 502 Bad Gateway after proxy.Close, got status=%d err=nil", res.statusCode)
			}
		case <-abortTimer.C:
			t.Fatal("in-flight client request did not unblock after proxy.Close")
		}
	})
}
