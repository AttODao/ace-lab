package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/gate"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
)

func TestMainSandboxExecTrampolineFailsClosedWithoutPolicyEnv(t *testing.T) {
	t.Setenv(procutil.SandboxPolicyEnvVar, "")
	for _, arg := range []string{"__sandbox-exec", procutil.DefaultTrampolineArg} {
		t.Run(arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run([]string{"ace-lab", arg, "--", "/bin/true"}, bytes.NewReader(nil), &stdout, &stderr)
			if code == 0 {
				t.Fatalf("run(%q) exited 0 without %s, want non-zero", arg, procutil.SandboxPolicyEnvVar)
			}
			if !strings.Contains(stderr.String(), procutil.ErrSandboxUnavailable.Error()) {
				t.Fatalf("stderr = %q, want ErrSandboxUnavailable", stderr.String())
			}
		})
	}
}

func TestBuildExecutionStackWiresSandboxPolicyAndSecretDenyPaths(t *testing.T) {
	tmp := t.TempDir()
	wtDir := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	authTok := filepath.Join(tmp, "auth.token")
	forgejoSec := filepath.Join(tmp, "forgejo.hmac")
	githubSec := filepath.Join(tmp, "github.hmac")
	gitlabSec := filepath.Join(tmp, "gitlab.token")
	genericSec := filepath.Join(tmp, "generic.hmac")
	vapidSec := filepath.Join(tmp, "vapid.key")
	whSec := filepath.Join(tmp, "webhook.hmac")
	apiKeySec := filepath.Join(tmp, "engine.key")

	unavailBackend := "seatbelt"
	if runtime.GOOS == "darwin" {
		unavailBackend = "bwrap"
	}
	failClosed := true
	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:                  filepath.Join(tmp, "data"),
			RuntimeDir:               filepath.Join(tmp, "run"),
			KnowledgeDir:             filepath.Join(tmp, "knowledge"),
			AuthTokenFile:            authTok,
			ForgejoWebhookSecretFile: forgejoSec,
			GitHubWebhookSecretFile:  githubSec,
			GitLabWebhookSecretFile:  gitlabSec,
			GenericWebhookSecretFile: genericSec,
			Notifications: config.NotificationsConfig{
				WebPushVAPIDPrivateKeyFile: vapidSec,
				Webhooks: []config.WebhookSinkConfig{
					{Name: "alerts", URL: "https://example.invalid/hook", HMACSecretFile: whSec},
				},
			},
			Execution: config.ExecutionConfig{
				LightConcurrency: 2,
				HeavyConcurrency: 1,
				Sandbox: config.SandboxConfig{
					Mode:              "workspace_write",
					Backend:           unavailBackend,
					FailIfUnavailable: &failClosed,
				},
			},
		},
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"test-eng": {
					Command:    "true",
					APIKeyFile: apiKeySec,
				},
			},
		},
	}

	// Verify buildDefaultSandboxPolicy populates TrampolineExe, TrampolineArg, daemon state dirs
	// (data_dir/db, data_dir/blobs, config_dir, knowledge_dir), and every daemon secret path
	// including all 4 inbound webhook secret files even when protectedPaths omits them.
	cfgDir := filepath.Join(tmp, "cfg")
	protected := []string{
		filepath.Join(bundle.Daemon.DataDir, "credentials"),
		authTok,
		vapidSec,
		whSec,
		apiKeySec,
	}
	pol := buildDefaultSandboxPolicy(bundle, cfgDir, protected)
	if pol == nil {
		t.Fatal("buildDefaultSandboxPolicy returned nil for mode=workspace_write")
	}
	if strings.TrimSpace(pol.TrampolineExe) == "" {
		t.Fatal("TrampolineExe is empty, want os.Executable()")
	}
	if pol.TrampolineArg != "__sandbox-exec" {
		t.Fatalf("TrampolineArg = %q, want __sandbox-exec", pol.TrampolineArg)
	}
	allWebhookSecrets := []string{forgejoSec, githubSec, gitlabSec, genericSec}
	wantDenied := append([]string{
		filepath.Join(bundle.Daemon.DataDir, "db"),
		filepath.Join(bundle.Daemon.DataDir, "blobs"),
		cfgDir,
		bundle.Daemon.KnowledgeDir,
	}, protected...)
	wantDenied = append(wantDenied, allWebhookSecrets...)
	for _, secretPath := range wantDenied {
		if !slices.Contains(pol.DeniedReadPaths, filepath.Clean(secretPath)) {
			t.Fatalf("DeniedReadPaths missing protected daemon path %q: %v", secretPath, pol.DeniedReadPaths)
		}
	}

	// Verify buildExecutionStack wires defaultSandbox into execRouter/LocalExecutor so an
	// unavailable backend fails closed with ErrSandboxUnavailable and 0 spawns (S9).
	stack, err := buildExecutionStack(bundle, cfgDir, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildExecutionStack: %v", err)
	}
	defer func() {
		if cerr := stack.Close(); cerr != nil {
			t.Errorf("stack.Close: %v", cerr)
		}
		stack.acpMgr.Shutdown(context.Background())
	}()

	// Negative assertions: Policy Broker must deny reading and writing all 4 inbound webhook secret files.
	pctx := policy.SessionContext{
		SessionID:    "sandbox-secret-check",
		WorktreePath: wtDir,
		Mode:         "act",
	}
	for _, whPath := range allWebhookSecrets {
		if perr := stack.broker.CheckPathAccess(pctx, whPath, policy.AccessRead); !errors.Is(perr, policy.ErrPolicyDenied) {
			t.Fatalf("Policy Broker CheckPathAccess(read, %q) = %v, want policy.ErrPolicyDenied", whPath, perr)
		}
		if perr := stack.broker.CheckPathAccess(pctx, whPath, policy.AccessWrite); !errors.Is(perr, policy.ErrPolicyDenied) {
			t.Fatalf("Policy Broker CheckPathAccess(write, %q) = %v, want policy.ErrPolicyDenied", whPath, perr)
		}
	}

	// Verify buildExecutionStack creates <runtime_dir>/scratch on disk when sandbox is active.
	scratchDir := filepath.Join(bundle.Daemon.RuntimeDir, "scratch")
	if info, serr := os.Stat(scratchDir); serr != nil || !info.IsDir() {
		t.Fatalf("expected buildExecutionStack to create scratch dir %q, info=%v err=%v", scratchDir, info, serr)
	}

	marker := filepath.Join(wtDir, "must_not_exist")
	out, execErr := stack.execRouter.SubmitOrRun(context.Background(), gate.ExecRequest{
		WorktreePath: wtDir,
		Cmd:          "touch " + marker,
		Backend:      "local",
		NoDetach:     true,
	})
	if !errors.Is(execErr, procutil.ErrSandboxUnavailable) {
		t.Fatalf("execRouter.SubmitOrRun err = %v, want ErrSandboxUnavailable", execErr)
	}
	if out.Status != gate.ExecStatusPolicyDenied {
		t.Fatalf("out.Status = %q, want policy_denied", out.Status)
	}
	if _, serr := os.Stat(marker); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("S9: marker file exists after fail-closed sandbox refusal (stat err=%v)", serr)
	}

	// Verify mode=off disables defaultSandbox and does not create scratch dir.
	offBundle := bundle
	offBundle.Daemon.RuntimeDir = filepath.Join(tmp, "run-off")
	offBundle.Daemon.Execution.Sandbox.Mode = "off"
	if got := buildDefaultSandboxPolicy(offBundle, cfgDir, protected); got != nil {
		t.Fatalf("buildDefaultSandboxPolicy(mode=off) = %+v, want nil", got)
	}
	offStack, oerr := buildExecutionStack(offBundle, cfgDir, nil, nil, nil)
	if oerr != nil {
		t.Fatalf("buildExecutionStack(mode=off): %v", oerr)
	}
	if cerr := offStack.Close(); cerr != nil {
		t.Fatalf("offStack.Close: %v", cerr)
	}
	offStack.acpMgr.Shutdown(context.Background())
	if _, serr := os.Stat(filepath.Join(offBundle.Daemon.RuntimeDir, "scratch")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("mode=off should not create scratch dir, stat err=%v", serr)
	}
}

func TestBuildExecutionStackWiresCredentialMasksAndSentinelProxyLifecycle(t *testing.T) {
	tmp := t.TempDir()
	wtDir := filepath.Join(tmp, "wt")
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatalf("mkdir wt: %v", err)
	}
	const realSecret = "super-secret-forge-token-999"
	secretFile := filepath.Join(tmp, "forge.secret")
	if err := os.WriteFile(secretFile, []byte(realSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write secretFile: %v", err)
	}

	unavailBackend := "seatbelt"
	if runtime.GOOS == "darwin" {
		unavailBackend = "bwrap"
	}
	failOpen := false
	allowNet := false
	sockPath := filepath.Join(tmp, "run", "sentinel.sock")

	bundle := config.Bundle{
		Daemon: config.DaemonConfig{
			DataDir:      filepath.Join(tmp, "data"),
			RuntimeDir:   filepath.Join(tmp, "run"),
			KnowledgeDir: filepath.Join(tmp, "knowledge"),
			Execution: config.ExecutionConfig{
				LightConcurrency: 2,
				HeavyConcurrency: 1,
				Sandbox: config.SandboxConfig{
					Mode:               "workspace_write",
					Backend:            unavailBackend,
					FailIfUnavailable:  &failOpen,
					AllowNetwork:       &allowNet,
					SentinelUnixSocket: sockPath,
					CredentialMasks: []config.CredentialMaskConfig{
						{
							EnvVar:       "FORGE_API_TOKEN",
							AllowedHosts: []string{"git.example.com"},
							SecretFile:   secretFile,
						},
					},
				},
			},
		},
	}

	pol := buildDefaultSandboxPolicy(bundle, cfgDir, nil)
	if pol == nil {
		t.Fatal("buildDefaultSandboxPolicy returned nil")
	}
	if !slices.Contains(pol.DeniedReadPaths, filepath.Clean(secretFile)) {
		t.Fatalf("DeniedReadPaths missing credential mask secret_file %q: %v", secretFile, pol.DeniedReadPaths)
	}
	if pol.SentinelUnixSocket != sockPath {
		t.Fatalf("SentinelUnixSocket = %q, want %q", pol.SentinelUnixSocket, sockPath)
	}

	// Poison host env to ensure masked child sees sentinel token instead of host secret.
	t.Setenv("FORGE_API_TOKEN", realSecret)

	stack, err := buildExecutionStack(bundle, cfgDir, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildExecutionStack: %v", err)
	}
	if stack.sentinelProxy == nil {
		t.Fatal("expected stack.sentinelProxy to be started when credential_masks configured")
	}
	if _, serr := os.Stat(sockPath); serr != nil {
		t.Fatalf("expected sentinel unix socket at %s, stat err=%v", sockPath, serr)
	}

	// Verify LocalExecutor injects proxy + sentinel env and never leaks realSecret.
	out, execErr := stack.execRouter.SubmitOrRun(context.Background(), gate.ExecRequest{
		WorktreePath: wtDir,
		Cmd:          `printf 'TOK=%s\nPROXY=%s\n' "$FORGE_API_TOKEN" "$HTTPS_PROXY"`,
		Backend:      "local",
		NoDetach:     true,
	})
	if execErr != nil || out.Status != gate.ExecStatusPassed {
		t.Fatalf("execRouter.SubmitOrRun: err=%v out=%#v", execErr, out)
	}
	if strings.Contains(out.Output, realSecret) {
		t.Fatalf("LocalExecutor child env leaked real secret: %q", out.Output)
	}
	wantSentinel := stack.sentinelProxy.ChildEnvMap()["FORGE_API_TOKEN"]
	if !strings.Contains(out.Output, "TOK="+wantSentinel) {
		t.Fatalf("LocalExecutor child env missing sentinel %q: %q", wantSentinel, out.Output)
	}
	if !strings.Contains(out.Output, "PROXY=unix://"+sockPath) {
		t.Fatalf("LocalExecutor child env missing proxy addr: %q", out.Output)
	}

	// Verify mcp.Server ace_shell also injects proxy + sentinel env and never leaks realSecret.
	pid := "demo"
	if err := stack.mcpSrv.RegisterSession("sess-sentinel", "tok-sentinel", &mcp.SessionState{
		Policy: policy.SessionContext{
			SessionID:        "sess-sentinel",
			PrimaryProjectID: &pid,
			WorktreePath:     wtDir,
			Mode:             "act",
		},
	}); err != nil {
		t.Fatalf("mcpSrv.RegisterSession: %v", err)
	}
	rawShellArgs, err := json.Marshal(map[string]any{
		"cmd": `printf 'SH_TOK=%s\nSH_PROXY=%s\n' "$FORGE_API_TOKEN" "$HTTPS_PROXY"`,
		"raw": true,
	})
	if err != nil {
		t.Fatalf("marshal ace_shell args: %v", err)
	}
	shellRes, callErr := stack.mcpSrv.CallToolInProcess(context.Background(), "sess-sentinel", "tok-sentinel", "ace_shell", rawShellArgs)
	if callErr != nil || shellRes.IsError || len(shellRes.Content) == 0 {
		t.Fatalf("mcpSrv ace_shell: err=%v res=%#v", callErr, shellRes)
	}
	shellOut := shellRes.Content[0].Text
	if strings.Contains(shellOut, realSecret) {
		t.Fatalf("ace_shell child env leaked real secret: %q", shellOut)
	}
	if !strings.Contains(shellOut, "SH_TOK="+wantSentinel) || !strings.Contains(shellOut, "SH_PROXY=unix://"+sockPath) {
		t.Fatalf("ace_shell child env missing sentinel/proxy: %q", shellOut)
	}

	// Verify clean lifecycle cleanup removes Unix socket on stack.Close().
	if cerr := stack.Close(); cerr != nil {
		t.Fatalf("stack.Close: %v", cerr)
	}
	stack.acpMgr.Shutdown(context.Background())
	if _, serr := os.Stat(sockPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("expected sentinel unix socket removed on stack.Close(), stat err=%v", serr)
	}

	// Negative: missing secret_file fails closed during buildExecutionStack.
	badBundle := bundle
	badBundle.Daemon.Execution.Sandbox.CredentialMasks = []config.CredentialMaskConfig{
		{
			EnvVar:       "MISSING_TOKEN",
			AllowedHosts: []string{"git.example.com"},
			SecretFile:   filepath.Join(tmp, "does-not-exist.secret"),
		},
	}
	if badStack, berr := buildExecutionStack(badBundle, cfgDir, nil, nil, nil); berr == nil {
		if cerr := badStack.Close(); cerr != nil {
			t.Errorf("unexpected close err: %v", cerr)
		}
		badStack.acpMgr.Shutdown(context.Background())
		t.Fatal("expected buildExecutionStack to fail closed on missing credential mask secret_file")
	}
}
