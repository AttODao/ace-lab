package procutil_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/procutil"
)

func TestRing64KAndCappedBuffer(t *testing.T) {
	var r procutil.Ring64K
	if n, err := r.Write([]byte("hello ")); err != nil || n != 6 {
		t.Fatalf("Write(hello ) = %d, %v", n, err)
	}
	if n, err := r.Write([]byte("world")); err != nil || n != 5 {
		t.Fatalf("Write(world) = %d, %v", n, err)
	}
	if got := r.String(); got != "hello world" {
		t.Fatalf("Ring64K.String() = %q, want %q", got, "hello world")
	}
	if r.TotalWritten() != 11 {
		t.Fatalf("TotalWritten = %d, want 11", r.TotalWritten())
	}

	// Overflow beyond 64 KiB: exact last 64 KiB retained.
	big := bytes.Repeat([]byte("A"), procutil.Ring64KSize)
	tail := []byte("TAIL-MARKER")
	if _, err := r.Write(big); err != nil {
		t.Fatalf("Write(big): %v", err)
	}
	if _, err := r.Write(tail); err != nil {
		t.Fatalf("Write(tail): %v", err)
	}
	gotBytes := r.Bytes()
	if len(gotBytes) != procutil.Ring64KSize {
		t.Fatalf("len(Bytes) = %d, want %d", len(gotBytes), procutil.Ring64KSize)
	}
	if !bytes.HasSuffix(gotBytes, tail) {
		t.Fatalf("ring tail mismatch: got suffix %q", gotBytes[len(gotBytes)-len(tail):])
	}

	// CappedBuffer retains prefix only and marks Truncated.
	cb := procutil.NewCappedBuffer(8)
	if n, err := cb.Write([]byte("12345")); err != nil || n != 5 {
		t.Fatalf("CappedBuffer.Write(5) = %d, %v", n, err)
	}
	if cb.Truncated() {
		t.Fatal("unexpected Truncated=true before limit")
	}
	if n, err := cb.Write([]byte("67890")); err != nil || n != 5 {
		t.Fatalf("CappedBuffer.Write(5) = %d, %v", n, err)
	}
	if !cb.Truncated() {
		t.Fatal("expected Truncated=true after overflow")
	}
	if cb.String() != "12345678" {
		t.Fatalf("CappedBuffer.String() = %q, want %q", cb.String(), "12345678")
	}
}

func TestUTF8TextHelpers(t *testing.T) {
	// Multi-byte UTF-8: each CJK char is 3 bytes.
	s := "日本語abc"
	if got := procutil.TruncateUTF8Bytes(s, 4); got != "日" || !utf8.ValidString(got) {
		t.Fatalf("TruncateUTF8Bytes(%q, 4) = %q", s, got)
	}
	if got := procutil.TruncateUTF8Bytes(s, 0); got != "" {
		t.Fatalf("TruncateUTF8Bytes(0) = %q, want empty", got)
	}
	if got := procutil.SuffixUTF8Bytes(s, 5); got != "abc" || !utf8.ValidString(got) {
		t.Fatalf("SuffixUTF8Bytes(%q, 5) = %q, want %q", s, got, "abc")
	}
	if got := procutil.TruncateUTF8Preview(s, 4); got != "日..." {
		t.Fatalf("TruncateUTF8Preview(%q, 4) = %q, want %q", s, got, "日...")
	}
	if got := procutil.TruncateUTF8Preview("short", 10); got != "short" {
		t.Fatalf("TruncateUTF8Preview(short, 10) = %q", got)
	}
	if got := procutil.TruncateUTF8Preview("abc", -5); got != "..." {
		t.Fatalf("TruncateUTF8Preview(abc, -5) = %q, want %q", got, "...")
	}
	if got := procutil.TruncateUTF8Preview("", -5); got != "" {
		t.Fatalf("TruncateUTF8Preview('', -5) = %q, want empty", got)
	}
	if got := procutil.TruncateRunes(s, 2); got != "日本" {
		t.Fatalf("TruncateRunes(%q, 2) = %q, want %q", s, got, "日本")
	}
}

func TestWriteFileAtomicAndSyncDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sample.txt")
	if err := procutil.WriteFileAtomic(target, ".test-*.tmp", []byte("v1"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	if err := procutil.SyncDir(dir); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "v1" {
		t.Fatalf("content = %q, want v1", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "sample.txt" {
		t.Fatalf("unexpected temp residue in %s: %v", dir, entries)
	}

	// Failure path: target is an existing directory -> rename fails and leaves 0 temp files.
	dirTarget := filepath.Join(dir, "existing-dir")
	if err := os.Mkdir(dirTarget, 0o700); err != nil {
		t.Fatalf("mkdir existing-dir: %v", err)
	}
	if err := procutil.WriteFileAtomic(dirTarget, ".fail-*.tmp", []byte("nope"), 0o600); err == nil {
		t.Fatal("expected WriteFileAtomic onto directory to fail")
	}
	entriesAfter, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir after failure: %v", err)
	}
	for _, ent := range entriesAfter {
		if strings.HasPrefix(ent.Name(), ".fail-") {
			t.Fatalf("leftover temp file after failed WriteFileAtomic: %s", ent.Name())
		}
	}
}

func TestConfigureCmdPGIDAndKillProcessGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Spawn a shell that traps SIGTERM and ignores it, plus a background child.
	cmd := exec.CommandContext(ctx, "sh", "-c", "trap '' TERM; sleep 30 & echo READY; wait")
	procutil.ConfigureCmdPGID(cmd, 500*time.Millisecond)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	buf := make([]byte, 64)
	n, err := stdout.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "READY") {
		t.Fatalf("read readiness: n=%d err=%v out=%q", n, err, string(buf[:n]))
	}
	pgid := cmd.Process.Pid
	if !procutil.PGIDAlive(pgid) {
		t.Fatalf("expected pgid %d to be alive", pgid)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	// Deterministic immediate escalation via closed channel from AfterFunc.
	immediate := make(chan time.Time)
	close(immediate)
	err = procutil.KillProcessGroup(pgid, func(time.Duration) <-chan time.Time { return immediate }, 100*time.Millisecond, 100*time.Millisecond, 2*time.Second, waitDone)
	if err == nil {
		t.Fatal("expected non-nil error after SIGKILL reap")
	}
	if procutil.PGIDAlive(pgid) {
		t.Fatalf("pgid %d survived KillProcessGroup", pgid)
	}
}

func TestPGIDGuardsAndBoundedWaitDone(t *testing.T) {
	if procutil.PGIDAlive(0) || procutil.PGIDAlive(1) || procutil.PGIDAlive(-1) {
		t.Fatal("PGIDAlive must return false for pgid <= 1")
	}
	if err := procutil.KillProcessGroup(1, nil, 10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond, nil); err == nil {
		t.Fatal("KillProcessGroup(1) must return error to prevent kill(-1, SIGKILL)")
	}
	cmd := exec.Command("true")
	procutil.ConfigureCmdPGID(cmd, 100*time.Millisecond)
	cmd.Process = &os.Process{Pid: 1}
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("ConfigureCmdPGID Cancel with Pid=1 returned unexpected err: %v", err)
	}

	// Verify KillProcessGroup bounds <-waitDone by reapWindow even if waitDone never delivers.
	stuckWait := make(chan error)
	immediate := make(chan time.Time)
	close(immediate)
	start := time.Now()
	err := procutil.KillProcessGroup(99999999, func(time.Duration) <-chan time.Time { return immediate }, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, stuckWait)
	if err == nil || !strings.Contains(err.Error(), "survived SIGKILL reap window") {
		t.Fatalf("expected reap window timeout error, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("KillProcessGroup did not bound stuck waitDone")
	}
}
