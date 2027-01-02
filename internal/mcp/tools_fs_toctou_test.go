package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

func newTOCTOUReadServer(t *testing.T, wt, knowledgeDir string, skillHits *atomic.Int64) (*Server, policy.SessionContext) {
	t.Helper()
	base := t.TempDir()
	broker := policy.NewBroker(
		&config.DaemonConfig{
			DataDir:      filepath.Join(base, "data"),
			KnowledgeDir: knowledgeDir,
			Approvals:    config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
		},
		policy.WithConfigDir(filepath.Join(base, "cfg")),
		policy.WithHomeDir(filepath.Join(base, "home")),
	)
	opts := []Option{}
	if knowledgeDir != "" {
		opts = append(opts, WithKnowledgeDir(knowledgeDir))
	}
	if skillHits != nil {
		opts = append(opts, WithSkillHitHook(func(_ context.Context, _, _, _ string) {
			skillHits.Add(1)
		}))
	}
	srv := NewServer(nil, nil, broker, opts...)
	pid := "demo"
	pctx := policy.SessionContext{
		SessionID:        "sess-toctou",
		PrimaryProjectID: &pid,
		WorktreePath:     wt,
		Mode:             "act",
	}
	return srv, pctx
}

func TestReadAuthorizedFileContentSymlinkSwapTOCTOUFailsClosed(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	targetFile := filepath.Join(wt, "doc.txt")
	if err := os.WriteFile(targetFile, []byte("authorized worktree content\n"), 0o600); err != nil {
		t.Fatalf("write targetFile: %v", err)
	}
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET-OUTSIDE-WORKTREE\n"), 0o600); err != nil {
		t.Fatalf("write secretFile: %v", err)
	}

	var skillHits atomic.Int64
	srv, pctx := newTOCTOUReadServer(t, wt, "", &skillHits)

	// Simulate an attacker swapping the authorized file with a symlink to an outside secret
	// after CheckPathAccess + ResolveCanonicalPath + Lstat, immediately before open.
	swapped := false
	canon, content, slug, errMsg := srv.readAuthorizedFileContentWithBeforeOpen(pctx, "doc.txt", func(c string) {
		swapped = true
		if err := os.Remove(c); err != nil {
			t.Errorf("remove target during swap: %v", err)
			return
		}
		if err := os.Symlink(secretFile, c); err != nil {
			t.Errorf("create symlink during swap: %v", err)
		}
	})
	if !swapped {
		t.Fatal("beforeOpen hook was not invoked")
	}
	if errMsg == "" {
		t.Fatalf("expected symlink-swap TOCTOU rejection, got canon=%q content=%q", canon, content)
	}
	if content != "" || strings.Contains(errMsg, "TOP-SECRET-OUTSIDE-WORKTREE") || slug != "" {
		t.Fatalf("TOCTOU rejection leaked content=%q slug=%q err=%q", content, slug, errMsg)
	}
	if got := skillHits.Load(); got != 0 {
		t.Fatalf("skillHits = %d on rejected TOCTOU read, want 0", got)
	}
}

func TestReadAuthorizedFileContentFIFOSwapTOCTOUFailsClosedWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	targetFile := filepath.Join(wt, "doc.txt")
	if err := os.WriteFile(targetFile, []byte("authorized worktree content\n"), 0o600); err != nil {
		t.Fatalf("write targetFile: %v", err)
	}

	var skillHits atomic.Int64
	srv, pctx := newTOCTOUReadServer(t, wt, "", &skillHits)

	type readResult struct {
		canon   string
		content string
		slug    string
		errMsg  string
		swapped bool
		swapErr error
	}
	done := make(chan readResult, 1)
	go func() {
		var swapped bool
		var swapErr error
		canon, content, slug, errMsg := srv.readAuthorizedFileContentWithBeforeOpen(pctx, "doc.txt", func(c string) {
			swapped = true
			if err := os.Remove(c); err != nil {
				swapErr = err
				return
			}
			if err := syscall.Mkfifo(c, 0o600); err != nil {
				swapErr = err
			}
		})
		done <- readResult{
			canon:   canon,
			content: content,
			slug:    slug,
			errMsg:  errMsg,
			swapped: swapped,
			swapErr: swapErr,
		}
	}()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case res := <-done:
		if !res.swapped {
			t.Fatal("beforeOpen hook was not invoked")
		}
		if res.swapErr != nil {
			t.Fatalf("FIFO swap setup failed: %v", res.swapErr)
		}
		if res.errMsg == "" {
			t.Fatalf("expected FIFO-swap TOCTOU rejection, got canon=%q content=%q", res.canon, res.content)
		}
		if !strings.Contains(res.errMsg, "not a regular file") {
			t.Fatalf("errMsg = %q, want non-regular-file rejection", res.errMsg)
		}
		if res.content != "" || res.slug != "" {
			t.Fatalf("FIFO-swap TOCTOU rejection leaked content=%q slug=%q", res.content, res.slug)
		}
		if got := skillHits.Load(); got != 0 {
			t.Fatalf("skillHits = %d on rejected FIFO-swap TOCTOU read, want 0", got)
		}
	case <-timer.C:
		t.Fatal("ace_read blocked on FIFO-swap TOCTOU open")
	}
}

func TestReadAuthorizedFileContentInodeSwapTOCTOUFailsClosed(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	targetFile := filepath.Join(wt, "swap.txt")
	if err := os.WriteFile(targetFile, []byte("original content\n"), 0o600); err != nil {
		t.Fatalf("write targetFile: %v", err)
	}
	replacement := filepath.Join(outside, "replaced.txt")
	if err := os.WriteFile(replacement, []byte("SWAPPED-INODE-SECRET\n"), 0o600); err != nil {
		t.Fatalf("write replacement: %v", err)
	}

	var skillHits atomic.Int64
	srv, pctx := newTOCTOUReadServer(t, wt, "", &skillHits)

	// Simulate an atomic rename / unlink+replace TOCTOU with a different regular file inode.
	canon, content, slug, errMsg := srv.readAuthorizedFileContentWithBeforeOpen(pctx, "swap.txt", func(c string) {
		if err := os.Rename(replacement, c); err != nil {
			t.Errorf("rename replacement over target: %v", err)
		}
	})
	if errMsg == "" {
		t.Fatalf("expected inode-swap TOCTOU rejection, got canon=%q content=%q", canon, content)
	}
	if !strings.Contains(errMsg, "file identity mismatch") {
		t.Fatalf("inode-swap err = %q, want substring %q", errMsg, "file identity mismatch")
	}
	if content != "" || strings.Contains(errMsg, "SWAPPED-INODE-SECRET") || slug != "" {
		t.Fatalf("inode-swap rejection leaked content=%q slug=%q err=%q", content, slug, errMsg)
	}
	if got := skillHits.Load(); got != 0 {
		t.Fatalf("skillHits = %d on rejected inode-swap read, want 0", got)
	}
}

func TestReadAuthorizedFileContentValidRegularAndInWorktreeSymlink(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	realFile := filepath.Join(wt, "real.txt")
	if err := os.WriteFile(realFile, []byte("valid worktree file\n"), 0o600); err != nil {
		t.Fatalf("write real.txt: %v", err)
	}
	inWorktreeLink := filepath.Join(wt, "alias.txt")
	if err := os.Symlink(realFile, inWorktreeLink); err != nil {
		t.Fatalf("symlink alias.txt: %v", err)
	}
	subDir := filepath.Join(wt, "dir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir dir: %v", err)
	}

	srv, pctx := newTOCTOUReadServer(t, wt, "", nil)

	// Positive: normal regular file succeeds.
	_, content, _, errMsg := srv.readAuthorizedFileContent(pctx, "real.txt")
	if errMsg != "" {
		t.Fatalf("readAuthorizedFileContent(real.txt) err = %q", errMsg)
	}
	if content != "valid worktree file\n" {
		t.Fatalf("content = %q, want %q", content, "valid worktree file\n")
	}

	// Positive: authorized symlink resolving inside the worktree still works because
	// ResolveCanonicalPath resolves to real.txt before Lstat + OpenFileNoFollow.
	_, content, _, errMsg = srv.readAuthorizedFileContent(pctx, "alias.txt")
	if errMsg != "" {
		t.Fatalf("readAuthorizedFileContent(alias.txt) err = %q", errMsg)
	}
	if content != "valid worktree file\n" {
		t.Fatalf("alias content = %q, want %q", content, "valid worktree file\n")
	}

	// Negative: directory rejected as non-regular file.
	_, content, _, errMsg = srv.readAuthorizedFileContent(pctx, "dir")
	if errMsg == "" || !strings.Contains(errMsg, "not a regular file") {
		t.Fatalf("readAuthorizedFileContent(dir) = (%q, %q), want non-regular error", content, errMsg)
	}
}

type capturingExecSubmitter struct {
	calls atomic.Int64
	last  ExecRequest
}

func (c *capturingExecSubmitter) SubmitOrRun(_ context.Context, req ExecRequest) (ExecResult, error) {
	c.calls.Add(1)
	c.last = req
	return ExecResult{Status: "passed", ExitCode: 0, Output: "exec-ok"}, nil
}

func unavailableSandboxBackendForTestOS() procutil.SandboxBackend {
	if runtime.GOOS == "darwin" {
		return procutil.SandboxBackendBwrap
	}
	return procutil.SandboxBackendSeatbelt
}

func TestMCPShellAndExecSandboxWiring(t *testing.T) {
	unavail := unavailableSandboxBackendForTestOS()
	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	broker := policy.NewBroker(
		&config.DaemonConfig{
			DataDir:   filepath.Join(root, "data"),
			Approvals: config.ApprovalsConfig{DenyGlobs: config.DefaultDenyGlobs},
		},
		policy.WithConfigDir(filepath.Join(root, "cfg")),
		policy.WithHomeDir(filepath.Join(root, "home")),
	)
	pid := "demo"
	makeState := func() *SessionState {
		return &SessionState{
			Policy: policy.SessionContext{
				SessionID:        "sess-sb",
				PrimaryProjectID: &pid,
				WorktreePath:     wt,
				Mode:             "act",
			},
		}
	}

	t.Run("ace_shell_fails_closed_zero_spawns_when_sandbox_unavailable", func(t *testing.T) {
		marker := filepath.Join(wt, "should_not_exist")
		srv := NewServer(nil, nil, broker,
			WithRTKPath(""),
			WithSandboxPolicy(&procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeWorkspaceWrite,
				Backend:           unavail,
				FailIfUnavailable: true,
			}),
		)
		rawArgs, err := json.Marshal(map[string]any{"cmd": "touch " + marker})
		if err != nil {
			t.Fatalf("marshal shell args: %v", err)
		}
		out, isErr := srv.toolShell(context.Background(), makeState(), rawArgs)
		if !isErr {
			t.Fatalf("toolShell succeeded unexpectedly: %q", out)
		}
		if !strings.Contains(out, procutil.ErrSandboxUnavailable.Error()) {
			t.Fatalf("toolShell err = %q, want ErrSandboxUnavailable", out)
		}
		if _, serr := os.Stat(marker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("S9: marker file exists despite fail-closed ErrSandboxUnavailable (stat err=%v)", serr)
		}
	})

	t.Run("ace_shell_runs_when_sandbox_mode_off_or_fail_open", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			pol  *procutil.SandboxPolicy
		}{
			{
				name: "mode_off",
				pol: &procutil.SandboxPolicy{
					Mode:              procutil.SandboxModeOff,
					Backend:           unavail,
					FailIfUnavailable: true,
				},
			},
			{
				name: "fail_open",
				pol: &procutil.SandboxPolicy{
					Mode:              procutil.SandboxModeWorkspaceWrite,
					Backend:           unavail,
					FailIfUnavailable: false,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := NewServer(nil, nil, broker, WithRTKPath(""), WithSandboxPolicy(tc.pol))
				rawArgs, err := json.Marshal(map[string]any{"cmd": "echo sandbox-pass"})
				if err != nil {
					t.Fatalf("marshal shell args: %v", err)
				}
				out, isErr := srv.toolShell(context.Background(), makeState(), rawArgs)
				if isErr {
					t.Fatalf("toolShell(%s) failed: %q", tc.name, out)
				}
				if strings.TrimSpace(out) != "sandbox-pass" {
					t.Fatalf("toolShell(%s) output = %q, want sandbox-pass", tc.name, out)
				}
			})
		}
	})

	t.Run("ace_exec_forwards_sandbox_policy_when_active", func(t *testing.T) {
		capExec := &capturingExecSubmitter{}
		srv := NewServer(nil, nil, broker,
			WithExecSubmitter(capExec),
			WithSandboxPolicy(&procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeWorkspaceWrite,
				Backend:           procutil.SandboxBackendLandlock,
				DeniedReadPaths:   []string{"/secret/token"},
				FailIfUnavailable: true,
				TrampolineExe:     "/usr/bin/ace-lab",
				TrampolineArg:     "__sandbox-exec",
			}),
		)
		rawArgs, err := json.Marshal(map[string]any{"cmd": "echo hello"})
		if err != nil {
			t.Fatalf("marshal exec args: %v", err)
		}
		out, isErr := srv.toolExec(context.Background(), makeState(), rawArgs)
		if isErr || out != "exec-ok" {
			t.Fatalf("toolExec got (%q, isErr=%t), want (exec-ok, false)", out, isErr)
		}
		if capExec.calls.Load() != 1 {
			t.Fatalf("exec calls = %d, want 1", capExec.calls.Load())
		}
		if capExec.last.Sandbox == nil {
			t.Fatal("ExecRequest.Sandbox = nil, want non-nil SandboxPolicy")
		}
		if capExec.last.Sandbox.Mode != procutil.SandboxModeWorkspaceWrite || capExec.last.Sandbox.WorktreePath != wt {
			t.Fatalf("forwarded Sandbox mismatch: %+v", capExec.last.Sandbox)
		}
		if capExec.last.Sandbox.TrampolineExe != "/usr/bin/ace-lab" || capExec.last.Sandbox.TrampolineArg != "__sandbox-exec" {
			t.Fatalf("forwarded Trampoline mismatch: %+v", capExec.last.Sandbox)
		}
	})

	t.Run("ace_shell_injects_sentinel_env_and_overrides_host_env", func(t *testing.T) {
		const hostSecret = "real-host-secret-must-not-leak"
		const sentinelTok = "ace_sentinel_0123456789abcdef0123456789abcdef"
		t.Setenv("MASKED_API_TOKEN", hostSecret)
		srv := NewServer(nil, nil, broker, WithRTKPath(""), WithSandboxPolicy(&procutil.SandboxPolicy{
			Mode:              procutil.SandboxModeWorkspaceWrite,
			Backend:           unavail,
			FailIfUnavailable: false,
			SentinelEnv: map[string]string{
				"MASKED_API_TOKEN": sentinelTok,
				"HTTP_PROXY":       "http://127.0.0.1:43210",
				"HTTPS_PROXY":      "http://127.0.0.1:43210",
			},
		}))
		rawArgs, err := json.Marshal(map[string]any{
			"cmd": `printf 'TOK=%s|PROXY=%s\n' "$MASKED_API_TOKEN" "$HTTPS_PROXY"`,
		})
		if err != nil {
			t.Fatalf("marshal shell args: %v", err)
		}
		out, isErr := srv.toolShell(context.Background(), makeState(), rawArgs)
		if isErr {
			t.Fatalf("toolShell(sentinel env) failed: %q", out)
		}
		if strings.Contains(out, hostSecret) {
			t.Fatalf("ace_shell leaked real host secret: %q", out)
		}
		want := "TOK=" + sentinelTok + "|PROXY=http://127.0.0.1:43210"
		if strings.TrimSpace(out) != want {
			t.Fatalf("toolShell output = %q, want %q", strings.TrimSpace(out), want)
		}
	})

	t.Run("ace_exec_omits_sandbox_when_mode_off", func(t *testing.T) {
		capExec := &capturingExecSubmitter{}
		srv := NewServer(nil, nil, broker,
			WithExecSubmitter(capExec),
			WithSandboxPolicy(&procutil.SandboxPolicy{Mode: procutil.SandboxModeOff}),
		)
		rawArgs, err := json.Marshal(map[string]any{"cmd": "echo hello"})
		if err != nil {
			t.Fatalf("marshal exec args: %v", err)
		}
		out, isErr := srv.toolExec(context.Background(), makeState(), rawArgs)
		if isErr || out != "exec-ok" {
			t.Fatalf("toolExec got (%q, isErr=%t), want (exec-ok, false)", out, isErr)
		}
		if capExec.last.Sandbox != nil {
			t.Fatalf("ExecRequest.Sandbox = %+v, want nil when mode=off", capExec.last.Sandbox)
		}
	})
}
