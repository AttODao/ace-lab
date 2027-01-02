package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// TestHelperProcess acts as an in-binary fake stdio JSON-RPC 2.0 LSP server when
// ACE_LSP_TEST_HELPER=1 is set in the child process environment.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("ACE_LSP_TEST_HELPER") != "1" {
		return
	}
	args := extractHelperArgs(os.Args)
	mode := args["mode"]
	if mode == "" {
		mode = "normal"
	}
	logPath := args["log"]
	pidPath := args["pid"]
	signalAddr := args["signal"]

	if pidPath != "" {
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			os.Exit(2)
		}
	}
	appendLog := func(line string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, werr := fmt.Fprintln(f, line)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			return
		}
	}
	writeMsg := func(v any) {
		payload, err := json.Marshal(v)
		if err != nil {
			os.Exit(3)
		}
		if err := writeLSPMessage(os.Stdout, payload); err != nil {
			os.Exit(4)
		}
	}
	notifySignal := func() {
		if signalAddr == "" {
			return
		}
		conn, err := net.Dial("tcp", signalAddr)
		if err == nil {
			if cerr := conn.Close(); cerr != nil {
				return
			}
		}
	}
	blockUntilKilled := func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGUSR1)
		<-sigCh
	}

	br := bufio.NewReader(os.Stdin)
	for {
		payload, err := readLSPMessage(br)
		if err != nil {
			os.Exit(0)
		}
		var env lspIncomingEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			continue
		}
		switch env.Method {
		case "initialize":
			appendLog("initialize")
			if mode == "slow_init" {
				notifySignal()
				blockUntilKilled()
			}
			// Emit a server-to-client request to ensure the client replies without stalling.
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      "srv-req-1",
				"method":  "window/workDoneProgress/create",
				"params":  map[string]any{"token": "init-1"},
			})
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result": map[string]any{
					"capabilities": map[string]any{
						"textDocumentSync": 1,
					},
				},
			})
		case "initialized":
			appendLog("initialized")
		case "textDocument/didOpen":
			var p struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
					Text    string `json:"text"`
				} `json:"textDocument"`
			}
			if err := json.Unmarshal(env.Params, &p); err != nil {
				continue
			}
			appendLog(fmt.Sprintf("didOpen v=%d uri=%s", p.TextDocument.Version, p.TextDocument.URI))
			if mode == "timeout" {
				notifySignal()
				continue
			}
			publishFakeDiags(writeMsg, p.TextDocument.URI, p.TextDocument.Version, p.TextDocument.Text)
			if mode == "hang_stdin" {
				notifySignal()
				// Stop reading os.Stdin forever so subsequent large writes fill the kernel pipe.
				blockUntilKilled()
			}
		case "textDocument/didChange":
			var p struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
				} `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
			}
			if err := json.Unmarshal(env.Params, &p); err != nil {
				continue
			}
			appendLog(fmt.Sprintf("didChange v=%d uri=%s", p.TextDocument.Version, p.TextDocument.URI))
			if mode == "crash_on_change" {
				os.Exit(1)
			}
			if mode == "timeout" {
				notifySignal()
				continue
			}
			text := ""
			if len(p.ContentChanges) > 0 {
				text = p.ContentChanges[len(p.ContentChanges)-1].Text
			}
			publishFakeDiags(writeMsg, p.TextDocument.URI, p.TextDocument.Version, text)
		case "shutdown":
			appendLog("shutdown")
			if mode == "hang_shutdown" {
				// Block intentionally so Close() must reap via KillProcessGroup.
				blockUntilKilled()
			}
			writeMsg(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result":  nil,
			})
		case "exit":
			appendLog("exit")
			if mode == "hang_shutdown" {
				blockUntilKilled()
			}
			os.Exit(0)
		}
	}
}

func extractHelperArgs(argv []string) map[string]string {
	out := make(map[string]string)
	foundSep := false
	for _, a := range argv {
		if !foundSep {
			if a == "--" {
				foundSep = true
			}
			continue
		}
		if k, v, ok := strings.Cut(a, "="); ok {
			out[k] = v
		}
	}
	return out
}

func publishFakeDiags(writeMsg func(any), uri string, version int, text string) {
	if strings.Contains(text, "STALE_FIRST:") && version > 1 {
		writeMsg(map[string]any{
			"jsonrpc": "2.0",
			"method":  "textDocument/publishDiagnostics",
			"params": map[string]any{
				"uri":     uri,
				"version": version - 1,
				"diagnostics": []map[string]any{
					{
						"range":    map[string]any{"start": map[string]int{"line": 0, "character": 0}},
						"severity": 1,
						"code":     "STALE",
						"source":   "fake-lsp",
						"message":  "stale diagnostic must be ignored",
					},
				},
			},
		})
	}
	diags := make([]map[string]any, 0, 2)
	// Emit warning before error intentionally to verify client-side severity sorting.
	if strings.Contains(text, "WARN:") {
		diags = append(diags, map[string]any{
			"range":    map[string]any{"start": map[string]int{"line": 0, "character": 2}},
			"severity": 2,
			"code":     42,
			"source":   "fake-lsp",
			"message":  "unused symbol",
		})
	}
	if strings.Contains(text, "ERR:") {
		diags = append(diags, map[string]any{
			"range":    map[string]any{"start": map[string]int{"line": 1, "character": 4}},
			"severity": 1,
			"code":     "E100",
			"source":   "fake-lsp",
			"message":  "syntax error\non line 2",
		})
	}
	writeMsg(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/publishDiagnostics",
		"params": map[string]any{
			"uri":         uri,
			"version":     version,
			"diagnostics": diags,
		},
	})
}

func fakeLSPSpec(t *testing.T, name, mode string, exts []string, idleTimeout, diagTimeout time.Duration, extraArgs ...string) (LSPServerSpec, string, string) {
	t.Helper()
	t.Setenv("ACE_LSP_TEST_HELPER", "1")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "lsp.log")
	pidPath := filepath.Join(dir, "lsp.pid")
	cmd := []string{
		os.Args[0],
		"-test.run=^TestHelperProcess$",
		"--",
		"mode=" + mode,
		"log=" + logPath,
		"pid=" + pidPath,
	}
	cmd = append(cmd, extraArgs...)
	return LSPServerSpec{
		ProjectID:   "proj-test",
		Name:        name,
		Command:     cmd,
		Extensions:  exts,
		IdleTimeout: idleTimeout,
		DiagTimeout: diagTimeout,
	}, logPath, pidPath
}

func readHelperPID(t *testing.T, pidPath string) int {
	t.Helper()
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read pid file %q: %v", pidPath, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid pid %q: %v", string(data), err)
	}
	return pid
}

func readHelperLogLines(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file %q: %v", logPath, err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestLSPManagerLazySpawnAndFormatDiagnostics(t *testing.T) {
	ws := t.TempDir()
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, logPath, pidPath := fakeLSPSpec(t, "go-fake", "normal", []string{".go"}, 30*time.Second, 3*time.Second)

	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("mgr.Close: %v", err)
		}
	})

	// S9: unmatched extension returns (nil, nil) and spawns 0 processes.
	diags, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "README.md", "# hello\n")
	if err != nil || diags != nil {
		t.Fatalf("unmatched extension = (%+v, %v), want (nil, nil)", diags, err)
	}
	if got := mgr.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after unmatched extension = %d, want 0", got)
	}
	if _, statErr := os.Stat(logPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no server log before lazy spawn, got statErr=%v", statErr)
	}

	// First matched edit lazily spawns the server and runs initialize -> initialized -> didOpen.
	diags, err = mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "main.go", "WARN: unused\nERR: bad\n")
	if err != nil {
		t.Fatalf("DiagnosticsAfterEdit(main.go): %v", err)
	}
	if got := mgr.ActiveClients(); got != 1 {
		t.Fatalf("ActiveClients = %d, want 1", got)
	}
	if len(diags) != 2 {
		t.Fatalf("diagnostics len = %d, want 2 (%+v)", len(diags), diags)
	}
	// Error must be sorted before warning, with 1-based Line/Col and decoded string/numeric codes.
	wantFirst := LSPDiagnostic{
		Line:     2,
		Col:      5,
		Severity: "error",
		Code:     "E100",
		Source:   "fake-lsp",
		Message:  "syntax error\non line 2",
	}
	wantSecond := LSPDiagnostic{
		Line:     1,
		Col:      3,
		Severity: "warning",
		Code:     "42",
		Source:   "fake-lsp",
		Message:  "unused symbol",
	}
	if diags[0] != wantFirst {
		t.Fatalf("diags[0] = %+v, want %+v", diags[0], wantFirst)
	}
	if diags[1] != wantSecond {
		t.Fatalf("diags[1] = %+v, want %+v", diags[1], wantSecond)
	}

	// FormatLSPDiagnostics checks: empty, full, singular, truncated.
	if empty := FormatLSPDiagnostics("main.go", nil, 10); empty != "" {
		t.Fatalf("FormatLSPDiagnostics(nil) = %q, want empty", empty)
	}
	formatted := FormatLSPDiagnostics("main.go", diags, 10)
	wantFormatted := strings.Join([]string{
		"LSP diagnostics (main.go: 2 issues):",
		"  main.go:2:5 [error] syntax error on line 2 (fake-lsp/E100)",
		"  main.go:1:3 [warning] unused symbol (fake-lsp/42)",
	}, "\n")
	if formatted != wantFormatted {
		t.Fatalf("FormatLSPDiagnostics:\n got:\n%s\nwant:\n%s", formatted, wantFormatted)
	}
	truncated := FormatLSPDiagnostics("main.go", diags, 1)
	wantTrunc := strings.Join([]string{
		"LSP diagnostics (main.go: 2 issues):",
		"  main.go:2:5 [error] syntax error on line 2 (fake-lsp/E100)",
		"  ... and 1 more diagnostics",
	}, "\n")
	if truncated != wantTrunc {
		t.Fatalf("FormatLSPDiagnostics truncated:\n got:\n%s\nwant:\n%s", truncated, wantTrunc)
	}
	single := FormatLSPDiagnostics("main.go", []LSPDiagnostic{{Line: 3, Col: 1, Severity: "info", Message: "note"}}, 10)
	wantSingle := "LSP diagnostics (main.go: 1 issue):\n  main.go:3:1 [info] note"
	if single != wantSingle {
		t.Fatalf("FormatLSPDiagnostics single:\n got:\n%s\nwant:\n%s", single, wantSingle)
	}

	pid := readHelperPID(t, pidPath)
	if !procutil.PGIDAlive(pid) {
		t.Fatalf("expected helper pid %d to be alive before Close", pid)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	if procutil.PGIDAlive(pid) {
		t.Fatalf("helper pgid %d survived mgr.Close", pid)
	}
	lines := readHelperLogLines(t, logPath)
	wantURI := pathToFileURI(filepath.Join(ws, "main.go"))
	wantLog := []string{
		"initialize",
		"initialized",
		"didOpen v=1 uri=" + wantURI,
		"shutdown",
		"exit",
	}
	if strings.Join(lines, "\n") != strings.Join(wantLog, "\n") {
		t.Fatalf("server protocol log:\n got:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(wantLog, "\n"))
	}
}

func TestLSPManagerDidChangeVersionsAndStaleFiltering(t *testing.T) {
	ws := t.TempDir()
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, logPath, pidPath := fakeLSPSpec(t, "go-fake", "normal", []string{"go"}, 30*time.Second, 3*time.Second)

	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("mgr.Close: %v", err)
		}
	})

	// v1: didOpen
	d1, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "app.go", "ERR: v1\n")
	if err != nil {
		t.Fatalf("edit v1: %v", err)
	}
	if len(d1) != 1 || d1[0].Code != "E100" {
		t.Fatalf("edit v1 diags = %+v, want 1 E100", d1)
	}
	pid1 := readHelperPID(t, pidPath)

	// v2: didChange with STALE_FIRST: server sends stale v1 error then v2 warning; must receive v2 only.
	d2, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "app.go", "STALE_FIRST:\nWARN: v2\n")
	if err != nil {
		t.Fatalf("edit v2: %v", err)
	}
	if len(d2) != 1 || d2[0].Severity != "warning" || d2[0].Code != "42" {
		t.Fatalf("edit v2 diags = %+v, want only v2 warning (code 42)", d2)
	}

	// v3: didChange clean file -> 0 diagnostics, same process reused.
	d3, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "app.go", "package main\n")
	if err != nil {
		t.Fatalf("edit v3: %v", err)
	}
	if len(d3) != 0 {
		t.Fatalf("edit v3 diags = %+v, want empty", d3)
	}
	if pid2 := readHelperPID(t, pidPath); pid2 != pid1 {
		t.Fatalf("server pid changed from %d to %d across edits", pid1, pid2)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}

	wantURI := pathToFileURI(filepath.Join(ws, "app.go"))
	wantLog := []string{
		"initialize",
		"initialized",
		"didOpen v=1 uri=" + wantURI,
		"didChange v=2 uri=" + wantURI,
		"didChange v=3 uri=" + wantURI,
		"shutdown",
		"exit",
	}
	gotLog := readHelperLogLines(t, logPath)
	if strings.Join(gotLog, "\n") != strings.Join(wantLog, "\n") {
		t.Fatalf("didChange protocol log:\n got:\n%s\nwant:\n%s", strings.Join(gotLog, "\n"), strings.Join(wantLog, "\n"))
	}
}

func TestLSPManagerTimeoutWithFakeClock(t *testing.T) {
	ws := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("ln.Close: %v", cerr)
		}
	})

	didOpenReceived := make(chan struct{})
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			if cerr := conn.Close(); cerr != nil {
				return
			}
			close(didOpenReceived)
		}
	}()

	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, _ := fakeLSPSpec(
		t, "slow-lsp", "timeout", []string{".ts"},
		30*time.Second, 2*time.Second,
		"signal="+ln.Addr().String(),
	)
	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
	t.Cleanup(func() {
		if cerr := mgr.Close(); cerr != nil {
			t.Errorf("mgr.Close: %v", cerr)
		}
	})

	errCh := make(chan error, 1)
	go func() {
		_, derr := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "index.ts", "export const x = 1;\n")
		errCh <- derr
	}()

	// Deterministically wait for the fake server to receive didOpen (timer already armed), then advance FakeClock.
	select {
	case <-didOpenReceived:
	case derr := <-errCh:
		t.Fatalf("DiagnosticsAfterEdit returned early before didOpen signal: %v", derr)
	}

	clock.Advance(2 * time.Second)
	derr := <-errCh
	if !errors.Is(derr, context.DeadlineExceeded) {
		t.Fatalf("timeout error = %v, want context.DeadlineExceeded", derr)
	}
}

func TestLSPManagerIdleReapWithFakeClock(t *testing.T) {
	ws := t.TempDir()
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, logPath, pidPath := fakeLSPSpec(t, "rs-fake", "normal", []string{".rs"}, 30*time.Second, 3*time.Second)

	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
	t.Cleanup(func() {
		if cerr := mgr.Close(); cerr != nil {
			t.Errorf("mgr.Close: %v", cerr)
		}
	})

	if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "lib.rs", "pub fn ok() {}\n"); err != nil {
		t.Fatalf("initial DiagnosticsAfterEdit: %v", err)
	}
	pid1 := readHelperPID(t, pidPath)
	if !procutil.PGIDAlive(pid1) {
		t.Fatalf("expected pid %d alive", pid1)
	}

	// Just before idle threshold: 0 clients reaped.
	clock.Advance(29 * time.Second)
	if reaped := mgr.ReapIdle(clock.Now()); reaped != 0 {
		t.Fatalf("ReapIdle at 29s = %d, want 0", reaped)
	}
	if got := mgr.ActiveClients(); got != 1 {
		t.Fatalf("ActiveClients at 29s = %d, want 1", got)
	}

	// Crossing idle threshold via direct ReapIdle(now): client is cleanly shut down and PGID reaped.
	if reaped := mgr.ReapIdle(clock.Now().Add(time.Second)); reaped != 1 {
		t.Fatalf("ReapIdle at 30s = %d, want 1", reaped)
	}
	if got := mgr.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after reap = %d, want 0", got)
	}
	if procutil.PGIDAlive(pid1) {
		t.Fatalf("pgid %d survived ReapIdle", pid1)
	}
	logText := strings.Join(readHelperLogLines(t, logPath), "\n")
	if !strings.Contains(logText, "shutdown") || !strings.Contains(logText, "exit") {
		t.Fatalf("expected shutdown+exit in log after idle reap, got:\n%s", logText)
	}

	// Next edit lazily spawns a fresh server with a new PID.
	if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "lib.rs", "pub fn ok2() {}\n"); err != nil {
		t.Fatalf("post-reap DiagnosticsAfterEdit: %v", err)
	}
	pid2 := readHelperPID(t, pidPath)
	if pid2 == pid1 {
		t.Fatalf("expected new server PID after reap, still got %d", pid1)
	}
	if got := mgr.ActiveClients(); got != 1 {
		t.Fatalf("ActiveClients after respawn = %d, want 1", got)
	}
}

func TestLSPManagerCloseReapsHungProcessGroup(t *testing.T) {
	ws := t.TempDir()
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, pidPath := fakeLSPSpec(t, "hung-lsp", "hang_shutdown", []string{".py"}, 30*time.Second, 3*time.Second)

	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
	if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "app.py", "def ok(): pass\n"); err != nil {
		t.Fatalf("DiagnosticsAfterEdit: %v", err)
	}
	pid := readHelperPID(t, pidPath)
	if !procutil.PGIDAlive(pid) {
		t.Fatalf("expected pid %d alive before Close", pid)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close on hung server: %v", err)
	}
	if procutil.PGIDAlive(pid) {
		t.Fatalf("hung pgid %d survived mgr.Close", pid)
	}
	// Idempotent second Close().
	if err := mgr.Close(); err != nil {
		t.Fatalf("second mgr.Close: %v", err)
	}
	// Calls after Close() fail closed with ErrLSPManagerClosed and spawn 0 clients.
	if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "app.py", "def x(): pass\n"); !errors.Is(err, ErrLSPManagerClosed) {
		t.Fatalf("DiagnosticsAfterEdit after Close = %v, want ErrLSPManagerClosed", err)
	}
	if got := mgr.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after Close = %d, want 0", got)
	}
}

func TestLSPManagerRespawnsAfterCrashAndConcurrentCalls(t *testing.T) {
	t.Run("respawn after unexpected exit", func(t *testing.T) {
		ws := t.TempDir()
		clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
		spec, _, pidPath := fakeLSPSpec(t, "crashy-lsp", "crash_on_change", []string{".go"}, 30*time.Second, 3*time.Second)

		mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
		t.Cleanup(func() {
			if cerr := mgr.Close(); cerr != nil {
				t.Errorf("mgr.Close: %v", cerr)
			}
		})

		// didOpen succeeds.
		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "a.go", "package a\n"); err != nil {
			t.Fatalf("didOpen failed: %v", err)
		}
		pid1 := readHelperPID(t, pidPath)

		// didChange triggers server exit -> returns error.
		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "a.go", "package a // change\n"); err == nil {
			t.Fatalf("expected error on crashed didChange, got nil")
		}

		// Next edit detects dead client, cleans it up, and spawns fresh server (didOpen succeeds).
		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "a.go", "package a // respawn\n"); err != nil {
			t.Fatalf("respawned DiagnosticsAfterEdit failed: %v", err)
		}
		pid2 := readHelperPID(t, pidPath)
		if pid2 == pid1 {
			t.Fatalf("expected new PID after crash respawn, got same %d", pid1)
		}
	})

	t.Run("concurrent edits share single lazy client", func(t *testing.T) {
		ws := t.TempDir()
		clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
		spec, _, _ := fakeLSPSpec(t, "conc-lsp", "normal", []string{".go"}, 30*time.Second, 5*time.Second)

		mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
		t.Cleanup(func() {
			if cerr := mgr.Close(); cerr != nil {
				t.Errorf("mgr.Close: %v", cerr)
			}
		})

		const workers = 6
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				name := fmt.Sprintf("f%d.go", idx)
				diags, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, name, "ERR: boom\n")
				if err != nil {
					errs <- err
					return
				}
				if len(diags) != 1 || diags[0].Code != "E100" {
					errs <- fmt.Errorf("worker %d: diags = %+v, want 1 E100", idx, diags)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent worker error: %v", err)
		}
		if got := mgr.ActiveClients(); got != 1 {
			t.Fatalf("ActiveClients after %d concurrent edits = %d, want 1", workers, got)
		}
	})
}

func TestLSPManagerProjectScopingAndIsolation(t *testing.T) {
	ws := t.TempDir()
	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	specA, logA, pidPathA := fakeLSPSpec(t, "gopls", "normal", []string{".go"}, 30*time.Second, 5*time.Second)
	specA.ProjectID = "proj-a"
	specB, logB, pidPathB := fakeLSPSpec(t, "gopls", "normal", []string{".go"}, 30*time.Second, 5*time.Second)
	specB.ProjectID = "proj-b"
	// Unscoped spec (empty ProjectID) must be ignored fail-closed.
	specEmpty, logEmpty, _ := fakeLSPSpec(t, "bad-empty", "normal", []string{".go"}, 30*time.Second, 5*time.Second)
	specEmpty.ProjectID = ""

	mgr := NewLSPManager([]LSPServerSpec{specEmpty, specA, specB}, clock)
	t.Cleanup(func() {
		if cerr := mgr.Close(); cerr != nil {
			t.Errorf("mgr.Close: %v", cerr)
		}
	})

	if mgr.HandlesPath("", "a.go") {
		t.Fatal("HandlesPath with empty projectID = true, want false")
	}
	if mgr.HandlesPath("proj-c", "a.go") {
		t.Fatal("HandlesPath for unconfigured proj-c = true, want false")
	}
	if !mgr.HandlesPath("proj-a", "a.go") || !mgr.HandlesPath("proj-b", "a.go") {
		t.Fatal("HandlesPath should be true for both proj-a and proj-b")
	}

	// Empty projectID and unrelated projectID spawn 0 processes.
	if diags, err := mgr.DiagnosticsAfterEdit(context.Background(), "", ws, "a.go", "ERR: no\n"); err != nil || diags != nil {
		t.Fatalf("empty projectID = (%+v, %v), want (nil, nil)", diags, err)
	}
	if diags, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-c", ws, "a.go", "ERR: no\n"); err != nil || diags != nil {
		t.Fatalf("unconfigured projectID = (%+v, %v), want (nil, nil)", diags, err)
	}
	if got := mgr.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients = %d, want 0", got)
	}

	// Editing under proj-a spawns ONLY proj-a's server.
	diagsA, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-a", ws, "a.go", "ERR: proj-a\n")
	if err != nil || len(diagsA) != 1 || diagsA[0].Code != "E100" {
		t.Fatalf("proj-a diags = (%+v, %v), want 1 E100", diagsA, err)
	}
	if _, statErr := os.Stat(logB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("proj-b LSP unexpectedly spawned during proj-a edit: statErr=%v", statErr)
	}
	if _, statErr := os.Stat(logEmpty); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("empty-projectID LSP unexpectedly spawned: statErr=%v", statErr)
	}

	// Editing under proj-b with identical server name ("gopls"), extension (".go"), and
	// workspaceRoot spawns a distinct process isolated from proj-a.
	diagsB, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-b", ws, "a.go", "WARN: proj-b\n")
	if err != nil || len(diagsB) != 1 || diagsB[0].Code != "42" {
		t.Fatalf("proj-b diags = (%+v, %v), want 1 warning code 42", diagsB, err)
	}
	if got := mgr.ActiveClients(); got != 2 {
		t.Fatalf("ActiveClients = %d, want 2 isolated per-project clients", got)
	}
	pidA := readHelperPID(t, pidPathA)
	pidB := readHelperPID(t, pidPathB)
	if pidA == pidB {
		t.Fatalf("proj-a and proj-b collided on same PID %d", pidA)
	}
	if len(readHelperLogLines(t, logA)) == 0 || len(readHelperLogLines(t, logB)) == 0 {
		t.Fatal("expected independent protocol logs for proj-a and proj-b")
	}
}

func TestLSPManagerBackgroundAndOpportunisticIdleReap(t *testing.T) {
	t.Run("background ticker reaps idle client without manual ReapIdle", func(t *testing.T) {
		ws := t.TempDir()
		clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
		spec, _, pidPath := fakeLSPSpec(t, "bg-reap-lsp", "normal", []string{".go"}, 20*time.Second, 3*time.Second)

		mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
		t.Cleanup(func() {
			if cerr := mgr.Close(); cerr != nil {
				t.Errorf("mgr.Close: %v", cerr)
			}
		})

		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "bg.go", "package bg\n"); err != nil {
			t.Fatalf("DiagnosticsAfterEdit: %v", err)
		}
		pid := readHelperPID(t, pidPath)
		if !procutil.PGIDAlive(pid) {
			t.Fatalf("expected pid %d alive", pid)
		}

		// Advancing clock past IdleTimeout fires the background reaper ticker automatically.
		clock.Advance(20 * time.Second)

		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		poll := time.NewTicker(5 * time.Millisecond)
		defer poll.Stop()
		for mgr.ActiveClients() != 0 || procutil.PGIDAlive(pid) {
			select {
			case <-deadline.C:
				t.Fatalf("background reaper did not reap idle pid %d (ActiveClients=%d)", pid, mgr.ActiveClients())
			case <-poll.C:
			}
		}
	})

	t.Run("opportunistic ReapIdle inside DiagnosticsAfterEdit", func(t *testing.T) {
		ws := t.TempDir()
		clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
		specA, _, pidPathA := fakeLSPSpec(t, "go-lsp", "normal", []string{".go"}, 30*time.Second, 3*time.Second)
		specA.ProjectID = "proj-a"
		specB, _, pidPathB := fakeLSPSpec(t, "py-lsp", "normal", []string{".py"}, 30*time.Second, 3*time.Second)
		specB.ProjectID = "proj-b"

		mgr := NewLSPManager([]LSPServerSpec{specA, specB}, clock)
		t.Cleanup(func() {
			if cerr := mgr.Close(); cerr != nil {
				t.Errorf("mgr.Close: %v", cerr)
			}
		})

		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-a", ws, "a.go", "package a\n"); err != nil {
			t.Fatalf("proj-a DiagnosticsAfterEdit: %v", err)
		}
		pidA := readHelperPID(t, pidPathA)

		// Age proj-a's lastUsed past its IdleTimeout without advancing the ticker so we prove
		// opportunistic ReapIdle inside proj-b's DiagnosticsAfterEdit performs the reap synchronously.
		mgr.mu.Lock()
		for _, c := range mgr.clients {
			c.stateMu.Lock()
			c.lastUsed = clock.Now().Add(-31 * time.Second)
			c.stateMu.Unlock()
		}
		mgr.mu.Unlock()

		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-b", ws, "b.py", "x = 1\n"); err != nil {
			t.Fatalf("proj-b DiagnosticsAfterEdit: %v", err)
		}
		pidB := readHelperPID(t, pidPathB)
		if procutil.PGIDAlive(pidA) {
			t.Fatalf("idle proj-a pid %d survived opportunistic ReapIdle", pidA)
		}
		if !procutil.PGIDAlive(pidB) {
			t.Fatalf("active proj-b pid %d should remain alive", pidB)
		}
		if got := mgr.ActiveClients(); got != 1 {
			t.Fatalf("ActiveClients = %d, want 1 (proj-b only)", got)
		}
	})
}

func TestLSPClientCloseDoesNotDeadlockOnHungStdin(t *testing.T) {
	ws := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("ln.Close: %v", cerr)
		}
	})

	stdinHung := make(chan struct{})
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			if cerr := conn.Close(); cerr != nil {
				return
			}
			close(stdinHung)
		}
	}()

	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, pidPath := fakeLSPSpec(
		t, "hung-stdin-lsp", "hang_stdin", []string{".go"},
		30*time.Second, 5*time.Second,
		"signal="+ln.Addr().String(),
	)
	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)

	if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "a.go", "package a\n"); err != nil {
		t.Fatalf("initial DiagnosticsAfterEdit: %v", err)
	}
	<-stdinHung
	pid := readHelperPID(t, pidPath)

	// Grab the live client so we can deterministically observe when the blocked write holds writeMu.
	mgr.mu.Lock()
	var liveClient *lspClient
	for _, c := range mgr.clients {
		liveClient = c
	}
	mgr.mu.Unlock()
	if liveClient == nil {
		t.Fatal("expected live client in manager")
	}

	// Send a >512 KiB didChange so stdin.Write fills the kernel pipe buffer and blocks while holding writeMu.
	writeErrCh := make(chan error, 1)
	go func() {
		_, derr := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "a.go", strings.Repeat("x", 512<<10))
		writeErrCh <- derr
	}()

	// Deterministically wait until the writer goroutine holds writeMu inside blocked stdin.Write.
	lockDeadline := time.NewTimer(5 * time.Second)
	defer lockDeadline.Stop()
	lockPoll := time.NewTicker(2 * time.Millisecond)
	defer lockPoll.Stop()
	for {
		if !liveClient.writeMu.TryLock() {
			break
		}
		liveClient.writeMu.Unlock()
		select {
		case derr := <-writeErrCh:
			t.Fatalf("expected didChange to block on full stdin pipe, got early return: %v", derr)
		case <-lockDeadline.C:
			t.Fatal("timed out waiting for didChange to block on full stdin pipe")
		case <-lockPoll.C:
		}
	}

	// Close() must break the hung stdin by killing the PGID FIRST (without locking writeMu) and return promptly.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- mgr.Close()
	}()

	closeTimer := time.NewTimer(5 * time.Second)
	defer closeTimer.Stop()
	select {
	case cerr := <-closeDone:
		if cerr != nil {
			t.Fatalf("mgr.Close on hung stdin returned error: %v", cerr)
		}
	case <-closeTimer.C:
		t.Fatal("mgr.Close deadlocked on hung stdin pipe")
	}

	if procutil.PGIDAlive(pid) {
		t.Fatalf("hung-stdin pgid %d survived mgr.Close", pid)
	}

	// Blocked didChange must also unblock with an error once stdin breaks.
	writeTimer := time.NewTimer(5 * time.Second)
	defer writeTimer.Stop()
	select {
	case derr := <-writeErrCh:
		if derr == nil {
			t.Fatal("expected blocked didChange to fail after Close, got nil")
		}
	case <-writeTimer.C:
		t.Fatal("blocked didChange did not unblock after mgr.Close")
	}
}

func TestLSPManagerCloseCancelsAndAwaitsInFlightSpawn(t *testing.T) {
	ws := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() {
		if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			t.Errorf("ln.Close: %v", cerr)
		}
	})

	initReached := make(chan struct{})
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			if cerr := conn.Close(); cerr != nil {
				return
			}
			close(initReached)
		}
	}()

	clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	spec, _, pidPath := fakeLSPSpec(
		t, "slow-init-lsp", "slow_init", []string{".go"},
		30*time.Second, 30*time.Second,
		"signal="+ln.Addr().String(),
	)
	mgr := NewLSPManager([]LSPServerSpec{spec}, clock)

	diagErrCh := make(chan error, 1)
	go func() {
		_, derr := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "slow.go", "package slow\n")
		diagErrCh <- derr
	}()

	// Wait until helper has started and is blocked inside initialize (in-flight m.starting).
	select {
	case <-initReached:
	case derr := <-diagErrCh:
		t.Fatalf("DiagnosticsAfterEdit returned early before initialize signal: %v", derr)
	}
	pid := readHelperPID(t, pidPath)
	if !procutil.PGIDAlive(pid) {
		t.Fatalf("expected slow-init pid %d alive before Close", pid)
	}

	// Close() must cancel m.ctx, await the in-flight spawn cleanup, and reap the child BEFORE returning.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- mgr.Close()
	}()

	closeTimer := time.NewTimer(5 * time.Second)
	defer closeTimer.Stop()
	select {
	case cerr := <-closeDone:
		if cerr != nil {
			t.Fatalf("mgr.Close during slow initialize failed: %v", cerr)
		}
	case <-closeTimer.C:
		t.Fatal("mgr.Close hung waiting on slow initialize")
	}

	if procutil.PGIDAlive(pid) {
		t.Fatalf("in-flight slow-init pgid %d survived mgr.Close", pid)
	}
	if got := mgr.ActiveClients(); got != 0 {
		t.Fatalf("ActiveClients after Close = %d, want 0", got)
	}

	diagTimer := time.NewTimer(5 * time.Second)
	defer diagTimer.Stop()
	select {
	case derr := <-diagErrCh:
		if !errors.Is(derr, ErrLSPManagerClosed) {
			t.Fatalf("DiagnosticsAfterEdit during Close = %v, want ErrLSPManagerClosed", derr)
		}
	case <-diagTimer.C:
		t.Fatal("DiagnosticsAfterEdit did not return after mgr.Close")
	}
}

func TestLSPManagerDiagnosticsAfterEditTimesOutOnHungStdinAndCleansUp(t *testing.T) {
	runCase := func(t *testing.T, cancelCtx bool) {
		ws := t.TempDir()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() {
			if cerr := ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
				t.Errorf("ln.Close: %v", cerr)
			}
		})

		stdinHung := make(chan struct{})
		go func() {
			conn, aerr := ln.Accept()
			if aerr == nil {
				if cerr := conn.Close(); cerr != nil {
					return
				}
				close(stdinHung)
			}
		}()

		const diagTimeout = 500 * time.Millisecond
		clock := config.NewFakeClock(time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
		spec, _, pidPath := fakeLSPSpec(
			t, "hung-stdin-timeout-lsp", "hang_stdin", []string{".go"},
			30*time.Second, diagTimeout,
			"signal="+ln.Addr().String(),
		)
		mgr := NewLSPManager([]LSPServerSpec{spec}, clock)
		t.Cleanup(func() {
			if cerr := mgr.Close(); cerr != nil {
				t.Errorf("mgr.Close: %v", cerr)
			}
		})

		if _, err := mgr.DiagnosticsAfterEdit(context.Background(), "proj-test", ws, "a.go", "package a\n"); err != nil {
			t.Fatalf("initial DiagnosticsAfterEdit: %v", err)
		}
		<-stdinHung
		pid := readHelperPID(t, pidPath)

		mgr.mu.Lock()
		var liveClient *lspClient
		for _, c := range mgr.clients {
			liveClient = c
		}
		mgr.mu.Unlock()
		if liveClient == nil {
			t.Fatal("expected live client in manager")
		}

		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Send >256 KiB edit (>128 KiB and larger than kernel pipe buffer) so stdin.Write blocks.
		editErrCh := make(chan error, 1)
		go func() {
			_, derr := mgr.DiagnosticsAfterEdit(reqCtx, "proj-test", ws, "a.go", strings.Repeat("y", 256<<10))
			editErrCh <- derr
		}()

		// Deterministically wait until the async notification writer holds writeMu inside blocked stdin.Write.
		lockDeadline := time.NewTimer(5 * time.Second)
		defer lockDeadline.Stop()
		lockPoll := time.NewTicker(2 * time.Millisecond)
		defer lockPoll.Stop()
		for {
			if !liveClient.writeMu.TryLock() {
				break
			}
			liveClient.writeMu.Unlock()
			select {
			case derr := <-editErrCh:
				t.Fatalf("expected large didChange to block on hung stdin pipe, got early return: %v", derr)
			case <-lockDeadline.C:
				t.Fatal("timed out waiting for large didChange to block on hung stdin pipe")
			case <-lockPoll.C:
			}
		}

		if cancelCtx {
			cancel()
		} else {
			clock.Advance(diagTimeout)
		}

		// DiagnosticsAfterEdit must return promptly without waiting for the wedged pipe.
		retTimer := time.NewTimer(5 * time.Second)
		defer retTimer.Stop()
		var gotErr error
		select {
		case gotErr = <-editErrCh:
		case <-retTimer.C:
			t.Fatal("DiagnosticsAfterEdit hung on blocked stdin write instead of returning on timeout/cancel")
		}
		wantErr := context.DeadlineExceeded
		if cancelCtx {
			wantErr = context.Canceled
		}
		if !errors.Is(gotErr, wantErr) {
			t.Fatalf("DiagnosticsAfterEdit err = %v, want %v", gotErr, wantErr)
		}

		// Hung client must be evicted immediately and must not pin inFlight or ReapIdle.
		if got := mgr.ActiveClients(); got != 0 {
			t.Fatalf("ActiveClients after hung-stdin eviction = %d, want 0", got)
		}
		liveClient.stateMu.Lock()
		inFlight := liveClient.inFlight
		liveClient.stateMu.Unlock()
		if inFlight != 0 {
			t.Fatalf("hung client inFlight = %d, want 0", inFlight)
		}

		// Async eviction must kill and reap the hung child process and unblock the writer goroutine.
		reapDone := make(chan struct{})
		go func() {
			mgr.closingWG.Wait()
			close(reapDone)
		}()
		reapTimer := time.NewTimer(5 * time.Second)
		defer reapTimer.Stop()
		select {
		case <-reapDone:
		case <-reapTimer.C:
			t.Fatal("timed out waiting for evicted hung LSP client cleanup")
		}

		if procutil.PGIDAlive(pid) {
			t.Fatalf("hung LSP child pgid %d survived eviction cleanup", pid)
		}
		if !liveClient.writeMu.TryLock() {
			t.Fatal("blocked writer goroutine still holds writeMu after cleanup (goroutine leak)")
		}
		liveClient.writeMu.Unlock()
	}

	t.Run("diag_timeout_evicts_and_reaps_hung_child", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("ctx_cancel_evicts_and_reaps_hung_child", func(t *testing.T) {
		runCase(t, true)
	})
}
