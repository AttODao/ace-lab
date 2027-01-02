package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

func boolPtr(v bool) *bool { return &v }

func unavailableBackendForCurrentOS() procutil.SandboxBackend {
	if runtime.GOOS == "darwin" {
		return procutil.SandboxBackendBwrap
	}
	return procutil.SandboxBackendSeatbelt
}

func TestLocalExecutorSandboxUnavailableFailsClosedZeroSpawns(t *testing.T) {
	unavailBackend := unavailableBackendForCurrentOS()

	t.Run("per_request_sandbox_policy", func(t *testing.T) {
		var started atomic.Int64
		marker := filepath.Join(t.TempDir(), "should_not_exist")
		exec := NewLocalExecutor(
			config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			WithLocalHooks(ExecutorHooks{
				OnStarted: func(_, _ string, _ int) { started.Add(1) },
			}),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			Cmd:      "touch " + marker,
			NoDetach: true,
			Sandbox: &procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeWorkspaceWrite,
				Backend:           unavailBackend,
				FailIfUnavailable: true,
			},
		})
		if !errors.Is(err, procutil.ErrSandboxUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
		}
		if out.Status != ExecStatusPolicyDenied {
			t.Fatalf("status = %q, want %q", out.Status, ExecStatusPolicyDenied)
		}
		if started.Load() != 0 {
			t.Fatalf("S9: started = %d, want 0 processes spawned", started.Load())
		}
		if _, serr := os.Stat(marker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("S9: marker file should not exist, stat err = %v", serr)
		}
	})

	t.Run("executor_default_sandbox_option", func(t *testing.T) {
		var started atomic.Int64
		marker := filepath.Join(t.TempDir(), "should_not_exist")
		exec := NewLocalExecutor(
			config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			WithLocalSandbox(&procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeReadOnly,
				Backend:           unavailBackend,
				FailIfUnavailable: true,
			}),
			WithLocalHooks(ExecutorHooks{
				OnStarted: func(_, _ string, _ int) { started.Add(1) },
			}),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			Cmd:      "touch " + marker,
			NoDetach: true,
		})
		if !errors.Is(err, procutil.ErrSandboxUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
		}
		if out.Status != ExecStatusPolicyDenied {
			t.Fatalf("status = %q, want %q", out.Status, ExecStatusPolicyDenied)
		}
		if started.Load() != 0 {
			t.Fatalf("S9: started = %d, want 0", started.Load())
		}
		if _, serr := os.Stat(marker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("S9: marker file should not exist, stat err = %v", serr)
		}
	})

	t.Run("execution_config_sandbox_defaults_fail_closed", func(t *testing.T) {
		var started atomic.Int64
		marker := filepath.Join(t.TempDir(), "should_not_exist")
		exec := NewLocalExecutor(
			config.ExecutionConfig{
				LightConcurrency: 2,
				HeavyConcurrency: 1,
				Sandbox: config.SandboxConfig{
					Mode:              "workspace_write",
					Backend:           string(unavailBackend),
					FailIfUnavailable: boolPtr(true),
				},
			},
			WithLocalHooks(ExecutorHooks{
				OnStarted: func(_, _ string, _ int) { started.Add(1) },
			}),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			Cmd:      "touch " + marker,
			NoDetach: true,
		})
		if !errors.Is(err, procutil.ErrSandboxUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxUnavailable", err)
		}
		if out.Status != ExecStatusPolicyDenied {
			t.Fatalf("status = %q, want %q", out.Status, ExecStatusPolicyDenied)
		}
		if started.Load() != 0 {
			t.Fatalf("S9: started = %d, want 0", started.Load())
		}
		if _, serr := os.Stat(marker); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("S9: marker file should not exist, stat err = %v", serr)
		}
	})
}

func TestLocalExecutorSandboxPassThroughModes(t *testing.T) {
	unavailBackend := unavailableBackendForCurrentOS()

	t.Run("fail_if_unavailable_false_passes_through", func(t *testing.T) {
		var started atomic.Int64
		exec := NewLocalExecutor(
			config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			WithLocalHooks(ExecutorHooks{
				OnStarted: func(_, _ string, _ int) { started.Add(1) },
			}),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			Cmd:      "echo sandbox-passthrough-ok",
			NoDetach: true,
			Sandbox: &procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeReadOnly,
				Backend:           unavailBackend,
				FailIfUnavailable: false,
			},
		})
		if err != nil {
			t.Fatalf("SubmitOrRun(fail_if_unavailable=false): %v", err)
		}
		if out.Status != ExecStatusPassed || strings.TrimSpace(out.Output) != "sandbox-passthrough-ok" {
			t.Fatalf("unexpected outcome: %#v", out)
		}
		if started.Load() != 1 {
			t.Fatalf("started = %d, want 1", started.Load())
		}
	})

	t.Run("request_mode_off_overrides_executor_default", func(t *testing.T) {
		exec := NewLocalExecutor(
			config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			WithLocalSandbox(&procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeReadOnly,
				Backend:           unavailBackend,
				FailIfUnavailable: true,
			}),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			Cmd:      "echo override-off-ok",
			NoDetach: true,
			Sandbox: &procutil.SandboxPolicy{
				Mode: procutil.SandboxModeOff,
			},
		})
		if err != nil {
			t.Fatalf("SubmitOrRun(override off): %v", err)
		}
		if out.Status != ExecStatusPassed || strings.TrimSpace(out.Output) != "override-off-ok" {
			t.Fatalf("unexpected outcome: %#v", out)
		}
	})
}

func TestLocalExecutorLandlockTrampolineWiring(t *testing.T) {
	if runtime.GOOS != "linux" {
		return
	}
	abi, err := procutil.ProbeLandlockABI()
	if err != nil || abi <= 0 {
		return
	}

	root := t.TempDir()
	wt := filepath.Join(root, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}

	trampScript := filepath.Join(root, "trampoline.sh")
	scriptBody := "#!/bin/sh\n" +
		"set -eu\n" +
		"printf 'ARGS=%s\\n' \"$*\"\n" +
		"printf 'POLICY=%s\\n' \"${ACE_LAB_SANDBOX_POLICY_JSON:-}\"\n"
	if err := os.WriteFile(trampScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write trampoline script: %v", err)
	}

	callerEnv := map[string]string{"CUSTOM_FLAG": "keep"}
	exec := NewLocalExecutor(config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1})
	out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
		Argv:         []string{"/bin/echo", "hello"},
		Env:          callerEnv,
		WorktreePath: wt,
		NoDetach:     true,
		Sandbox: &procutil.SandboxPolicy{
			Mode:              procutil.SandboxModeWorkspaceWrite,
			Backend:           procutil.SandboxBackendLandlock,
			FailIfUnavailable: true,
			TrampolineExe:     trampScript,
			TrampolineArg:     "__ace_sandbox_exec",
		},
	})
	if err != nil {
		t.Fatalf("SubmitOrRun(landlock): err=%v out=%#v", err, out)
	}
	if out.Status != ExecStatusPassed {
		t.Fatalf("status = %q, want passed (output=%s stderr=%s)", out.Status, out.Output, out.Stderr)
	}
	if _, mutated := callerEnv[procutil.SandboxPolicyEnvVar]; mutated {
		t.Fatal("SubmitOrRun must not mutate caller req.Env map")
	}

	var gotArgs, gotPolicyJSON string
	for _, line := range strings.Split(strings.TrimSpace(out.Output), "\n") {
		if v, ok := strings.CutPrefix(line, "ARGS="); ok {
			gotArgs = v
		}
		if v, ok := strings.CutPrefix(line, "POLICY="); ok {
			gotPolicyJSON = v
		}
	}
	wantArgs := "__ace_sandbox_exec -- /bin/echo hello"
	if gotArgs != wantArgs {
		t.Fatalf("trampoline args = %q, want %q", gotArgs, wantArgs)
	}
	var decoded procutil.SandboxPolicy
	if err := json.Unmarshal([]byte(gotPolicyJSON), &decoded); err != nil {
		t.Fatalf("unmarshal policy JSON %q: %v", gotPolicyJSON, err)
	}
	if decoded.Mode != procutil.SandboxModeWorkspaceWrite || decoded.WorktreePath != wt || decoded.Backend != procutil.SandboxBackendLandlock {
		t.Fatalf("decoded policy mismatch: %#v", decoded)
	}
}

func TestLocalExecutorCredentialMasksAndSentinelProxyWiring(t *testing.T) {
	unavailBackend := unavailableBackendForCurrentOS()
	root := t.TempDir()
	const realSecret = "gate-super-secret-token-xyz"
	secretFile := filepath.Join(root, "api.token")
	if err := os.WriteFile(secretFile, []byte(realSecret+"\r\n"), 0o600); err != nil {
		t.Fatalf("write secretFile: %v", err)
	}

	t.Run("load_credential_mask_specs_positive_and_negative", func(t *testing.T) {
		specs, err := LoadCredentialMaskSpecs([]config.CredentialMaskConfig{
			{EnvVar: "API_TOKEN", AllowedHosts: []string{"api.example.com"}, SecretFile: secretFile},
		})
		if err != nil {
			t.Fatalf("LoadCredentialMaskSpecs: %v", err)
		}
		if len(specs) != 1 || specs[0].EnvVar != "API_TOKEN" || specs[0].RealValue != realSecret {
			t.Fatalf("unexpected specs: %#v", specs)
		}

		emptyFile := filepath.Join(root, "empty.token")
		if err := os.WriteFile(emptyFile, []byte("\n"), 0o600); err != nil {
			t.Fatalf("write emptyFile: %v", err)
		}
		if _, err := LoadCredentialMaskSpecs([]config.CredentialMaskConfig{
			{EnvVar: "EMPTY", AllowedHosts: []string{"api.example.com"}, SecretFile: emptyFile},
		}); err == nil {
			t.Fatal("expected error for empty secret file")
		}
		if _, err := LoadCredentialMaskSpecs([]config.CredentialMaskConfig{
			{EnvVar: "MISS", AllowedHosts: []string{"api.example.com"}, SecretFile: filepath.Join(root, "missing")},
		}); err == nil {
			t.Fatal("expected error for missing secret file")
		}
	})

	t.Run("shared_sentinel_proxy_injects_and_overrides_host_env", func(t *testing.T) {
		proxy, err := StartSentinelProxyFromConfig(config.SandboxConfig{
			CredentialMasks: []config.CredentialMaskConfig{
				{EnvVar: "GATE_API_TOKEN", AllowedHosts: []string{"api.example.com"}, SecretFile: secretFile},
			},
		})
		if err != nil {
			t.Fatalf("StartSentinelProxyFromConfig: %v", err)
		}
		defer func() {
			if cerr := proxy.Close(); cerr != nil {
				t.Errorf("proxy.Close: %v", cerr)
			}
		}()

		t.Setenv("GATE_API_TOKEN", realSecret)
		exec := NewLocalExecutor(
			config.ExecutionConfig{LightConcurrency: 2, HeavyConcurrency: 1},
			WithLocalSandbox(&procutil.SandboxPolicy{
				Mode:              procutil.SandboxModeWorkspaceWrite,
				Backend:           unavailBackend,
				FailIfUnavailable: false,
			}),
			WithLocalSentinelProxy(proxy),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			WorktreePath: root,
			Cmd:          `printf 'TOK=%s|PROXY=%s\n' "$GATE_API_TOKEN" "$HTTPS_PROXY"`,
			NoDetach:     true,
		})
		if err != nil || out.Status != ExecStatusPassed {
			t.Fatalf("SubmitOrRun: err=%v out=%#v", err, out)
		}
		if strings.Contains(out.Output, realSecret) {
			t.Fatalf("child output leaked real secret: %q", out.Output)
		}
		want := "TOK=" + proxy.ChildEnvMap()["GATE_API_TOKEN"] + "|PROXY=" + proxy.Addr()
		if strings.TrimSpace(out.Output) != want {
			t.Fatalf("child output = %q, want %q", strings.TrimSpace(out.Output), want)
		}
	})

	t.Run("config_only_credential_masks_auto_start_and_cleanup_proxy", func(t *testing.T) {
		t.Setenv("GATE_AUTO_TOKEN", realSecret)
		sockPath := filepath.Join(root, "auto-sentinel.sock")
		exec := NewLocalExecutor(config.ExecutionConfig{
			LightConcurrency: 2,
			HeavyConcurrency: 1,
			Sandbox: config.SandboxConfig{
				Mode:               "workspace_write",
				Backend:            string(unavailBackend),
				FailIfUnavailable:  boolPtr(false),
				AllowNetwork:       boolPtr(false),
				SentinelUnixSocket: sockPath,
				CredentialMasks: []config.CredentialMaskConfig{
					{EnvVar: "GATE_AUTO_TOKEN", AllowedHosts: []string{"api.example.com"}, SecretFile: secretFile},
				},
			},
		})
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			WorktreePath: root,
			Cmd:          `printf 'TOK=%s|PROXY=%s\n' "$GATE_AUTO_TOKEN" "$HTTPS_PROXY"`,
			NoDetach:     true,
		})
		if err != nil || out.Status != ExecStatusPassed {
			t.Fatalf("SubmitOrRun(config masks): err=%v out=%#v", err, out)
		}
		if strings.Contains(out.Output, realSecret) {
			t.Fatalf("child output leaked real secret: %q", out.Output)
		}
		expectedSock := perJobSentinelUnixSocketPath(sockPath, out.JobID)
		if !strings.Contains(out.Output, "TOK=ace_sentinel_") || !strings.Contains(out.Output, "PROXY=unix://"+expectedSock) {
			t.Fatalf("unexpected child output: %q (want per-job socket %q)", out.Output, expectedSock)
		}
		// Job-scoped sentinel proxy must clean up its per-job Unix socket when job finishes.
		if _, serr := os.Stat(expectedSock); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected job sentinel unix socket %q cleaned up, stat err=%v", expectedSock, serr)
		}
		if _, serr := os.Stat(sockPath); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("base sentinel unix socket path %q should not remain, stat err=%v", sockPath, serr)
		}
	})

	t.Run("concurrent_jobs_use_distinct_sentinel_unix_sockets_without_collision", func(t *testing.T) {
		t.Setenv("GATE_AUTO_TOKEN", realSecret)
		sockDir, err := os.MkdirTemp("", "ace-sx-*")
		if err != nil {
			t.Fatalf("mkdir short sockDir: %v", err)
		}
		t.Cleanup(func() {
			if rerr := os.RemoveAll(sockDir); rerr != nil {
				t.Errorf("remove sockDir: %v", rerr)
			}
		})
		sockPath := filepath.Join(sockDir, "sentinel.sock")
		exec := NewLocalExecutor(config.ExecutionConfig{
			LightConcurrency: 4,
			HeavyConcurrency: 2,
			Sandbox: config.SandboxConfig{
				Mode:               "workspace_write",
				Backend:            string(unavailBackend),
				FailIfUnavailable:  boolPtr(false),
				AllowNetwork:       boolPtr(false),
				SentinelUnixSocket: sockPath,
				CredentialMasks: []config.CredentialMaskConfig{
					{EnvVar: "GATE_AUTO_TOKEN", AllowedHosts: []string{"api.example.com"}, SecretFile: secretFile},
				},
			},
		})

		ready1 := filepath.Join(root, "ready1.fifo")
		ready2 := filepath.Join(root, "ready2.fifo")
		go1 := filepath.Join(root, "go1.fifo")
		go2 := filepath.Join(root, "go2.fifo")
		for _, fifo := range []string{ready1, ready2, go1, go2} {
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatalf("mkfifo %s: %v", fifo, err)
			}
		}

		makeCmd := func(readyFIFO, goFIFO string) string {
			return fmt.Sprintf(
				`sock="${HTTPS_PROXY#unix://}"; test -S "$sock" || exit 41; printf 'ready\n' > %q; read -r _ < %q; test -S "$sock" || exit 42; printf 'TOK=%%s|PROXY=%%s\n' "$GATE_AUTO_TOKEN" "$HTTPS_PROXY"`,
				readyFIFO, goFIFO,
			)
		}

		type jobRes struct {
			out ExecOutcome
			err error
		}
		res1Ch := make(chan jobRes, 1)
		res2Ch := make(chan jobRes, 1)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
				WorktreePath: root,
				Cmd:          makeCmd(ready1, go1),
				NoDetach:     true,
			})
			res1Ch <- jobRes{out: out, err: err}
		}()
		go func() {
			defer wg.Done()
			out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
				WorktreePath: root,
				Cmd:          makeCmd(ready2, go2),
				NoDetach:     true,
			})
			res2Ch <- jobRes{out: out, err: err}
		}()

		readReady := func(fifo string) <-chan error {
			ch := make(chan error, 1)
			go func() {
				_, rerr := os.ReadFile(fifo)
				ch <- rerr
			}()
			return ch
		}
		r1Ch := readReady(ready1)
		r2Ch := readReady(ready2)

		waitTimer := time.NewTimer(10 * time.Second)
		defer waitTimer.Stop()
		readyCount := 0
		for readyCount < 2 {
			select {
			case rerr := <-r1Ch:
				r1Ch = nil
				if rerr != nil {
					t.Fatalf("read ready1: %v", rerr)
				}
				readyCount++
			case rerr := <-r2Ch:
				r2Ch = nil
				if rerr != nil {
					t.Fatalf("read ready2: %v", rerr)
				}
				readyCount++
			case res := <-res1Ch:
				t.Fatalf("job1 exited early before barrier: err=%v out=%#v", res.err, res.out)
			case res := <-res2Ch:
				t.Fatalf("job2 exited early before barrier: err=%v out=%#v", res.err, res.out)
			case <-waitTimer.C:
				t.Fatal("timed out waiting for both concurrent jobs to start")
			}
		}

		// Both jobs are live simultaneously; release both so each re-checks test -S "$sock".
		if err := os.WriteFile(go1, []byte("go\n"), 0o600); err != nil {
			t.Fatalf("write go1: %v", err)
		}
		if err := os.WriteFile(go2, []byte("go\n"), 0o600); err != nil {
			t.Fatalf("write go2: %v", err)
		}

		wg.Wait()
		res1 := <-res1Ch
		res2 := <-res2Ch

		for idx, res := range []jobRes{res1, res2} {
			if res.err != nil || res.out.Status != ExecStatusPassed {
				t.Fatalf("job%d failed: err=%v out=%#v", idx+1, res.err, res.out)
			}
			if strings.Contains(res.out.Output, realSecret) {
				t.Fatalf("job%d leaked real secret: %q", idx+1, res.out.Output)
			}
		}
		if res1.out.JobID == res2.out.JobID {
			t.Fatalf("expected distinct JobIDs, both got %q", res1.out.JobID)
		}
		sock1 := filepath.Join(sockDir, fmt.Sprintf("sentinel-%s.sock", res1.out.JobID))
		sock2 := filepath.Join(sockDir, fmt.Sprintf("sentinel-%s.sock", res2.out.JobID))
		if sock1 == sock2 {
			t.Fatalf("expected distinct socket paths, both got %q", sock1)
		}
		if !strings.Contains(res1.out.Output, "TOK=ace_sentinel_") || !strings.Contains(res1.out.Output, "PROXY=unix://"+sock1) {
			t.Fatalf("job1 output = %q, want PROXY=unix://%s", res1.out.Output, sock1)
		}
		if !strings.Contains(res2.out.Output, "TOK=ace_sentinel_") || !strings.Contains(res2.out.Output, "PROXY=unix://"+sock2) {
			t.Fatalf("job2 output = %q, want PROXY=unix://%s", res2.out.Output, sock2)
		}
		for _, s := range []string{sock1, sock2, sockPath} {
			if _, serr := os.Stat(s); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("expected unix socket %q cleaned up, stat err=%v", s, serr)
			}
		}
	})

	t.Run("missing_secret_file_fails_closed_zero_spawns", func(t *testing.T) {
		var started atomic.Int64
		exec := NewLocalExecutor(
			config.ExecutionConfig{
				LightConcurrency: 2,
				HeavyConcurrency: 1,
				Sandbox: config.SandboxConfig{
					Mode:              "workspace_write",
					Backend:           string(unavailBackend),
					FailIfUnavailable: boolPtr(false),
					CredentialMasks: []config.CredentialMaskConfig{
						{EnvVar: "BROKEN", AllowedHosts: []string{"api.example.com"}, SecretFile: filepath.Join(root, "nope")},
					},
				},
			},
			WithLocalHooks(ExecutorHooks{
				OnStarted: func(_, _ string, _ int) { started.Add(1) },
			}),
		)
		out, err := exec.SubmitOrRun(context.Background(), ExecRequest{
			WorktreePath: root,
			Cmd:          "echo should-not-run",
			NoDetach:     true,
		})
		if err == nil {
			t.Fatal("expected error for missing secret file")
		}
		if out.Status != ExecStatusPolicyDenied {
			t.Fatalf("status = %q, want policy_denied", out.Status)
		}
		if started.Load() != 0 {
			t.Fatalf("S9: started = %d, want 0", started.Load())
		}
	})
}
