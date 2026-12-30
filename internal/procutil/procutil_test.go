package procutil_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestScrubSecrets(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "bearer_header_and_json",
			in:   `Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.abc_123 {"auth":"Bearer tok-xyz/+=1"}`,
			want: `Authorization: Bearer [REDACTED] {"auth":"Bearer [REDACTED]"}`,
		},
		{
			name: "provider_tokens",
			in:   "openai=sk-proj_1234567890AB gh=ghp_12345678901234567890 gho=gho_ABCDEFGHIJ1234567890 pat=github_pat_1234567890_ABCDEFGHIJ slack=xoxb-1234567890-abcdef",
			want: "openai=[REDACTED] gh=[REDACTED] gho=[REDACTED] pat=[REDACTED] slack=[REDACTED]",
		},
		{
			name: "slack_variants",
			in:   "xoxa-1234567890 xoxp-1234567890 xoxr-1234567890 xoxs-1234567890",
			want: "[REDACTED] [REDACTED] [REDACTED] [REDACTED]",
		},
		{
			name: "url_credentials_without_corrupting_normal_urls",
			in:   "clone https://alice:s3cr3t@git.example.com:8443/org/repo.git and https://public.example.com:443/a@b",
			want: "clone https://[REDACTED]@git.example.com:8443/org/repo.git and https://public.example.com:443/a@b",
		},
		{
			name: "cli_flags_equals_and_space",
			in:   `cmd --token=tok123 --password="my secret" --api-key='k_999' --secret=secval --token sp1 --password "sp 2" --api-key sp3 --secret sp4`,
			want: `cmd --token=[REDACTED] --password=[REDACTED] --api-key=[REDACTED] --secret=[REDACTED] --token [REDACTED] --password [REDACTED] --api-key [REDACTED] --secret [REDACTED]`,
		},
		{
			name: "preserves_multibyte_utf8_and_non_secret_words",
			in:   "日本語ログ task-123456789012 絵文字🚀 --token=秘密鍵 Bearer トークン123",
			want: "日本語ログ task-123456789012 絵文字🚀 --token=[REDACTED] Bearer [REDACTED]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := procutil.ScrubSecrets(tc.in)
			if !utf8.ValidString(got) {
				t.Fatalf("ScrubSecrets(%q) produced invalid UTF-8: %q", tc.in, got)
			}
			if got != tc.want {
				t.Fatalf("ScrubSecrets(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestContainsProseSecret(t *testing.T) {
	benign := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"bearer_or_prose", "auth via `/run/ace-secrets/auth-token` Bearer or `ace_lab_auth` cookie"},
		{"bearer_token_prose", "Use Bearer token in Authorization header"},
		{"bearer_auth_prose", "Bearer auth scheme or Bearer authorization header"},
		{"bearer_env_var", "read_file redacts tokens like `Bearer $TOKEN` to `Bearer ***`"},
		{"bearer_redacted", "Authorization: Bearer [REDACTED]"},
		{"bearer_sentence_punct", "Use Bearer token. Also verify Bearer [REDACTED]."},
		{"bearer_ordinary_prose_words", "Enable Bearer verification and Bearer middleware on Bearer requests."},
		{"cli_flag_placeholder", "cmd --token $API_TOKEN --password *** --secret placeholder"},
		{"cli_flag_punct_and_prose", "Configure --token <your-token>. Never hardcode --secret placeholder. Avoid --token flags or --secret values."},
		{"cli_flag_braced_env", "Pass --token ${ACE_AUTH_TOKEN} or --secret ${my_secret}."},
		{"url_creds_placeholder", "https://user:pass@example.com/repo and https://user:$TOKEN@example.com/repo"},
	}
	for _, tc := range benign {
		t.Run("benign_"+tc.name, func(t *testing.T) {
			if procutil.ContainsProseSecret(tc.in) {
				t.Fatalf("ContainsProseSecret(%q) = true, want false", tc.in)
			}
		})
	}

	secrets := []struct {
		name string
		in   string
	}{
		{"bearer_jwt", "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.abc_123"},
		{"bearer_hex_token", "Authorization: Bearer abcdef1234567890"},
		{"bearer_pure_hex_lower", "Authorization: Bearer deadbeefcafebabe"},
		{"bearer_short_symbol_token", "Bearer tok-xyz/+=1"},
		{"bearer_utf8_token", "Bearer トークン123"},
		{"bearer_dollar_bcrypt", "Authorization: Bearer $2b$12$R9h/cIPz0gi.URNNX3kh2OPST9/PgBkqquzi.Ss7KIUgO2t0jWMUW"},
		{"provider_openai", "openai=sk-proj_1234567890AB"},
		{"provider_github", "ghp_12345678901234567890"},
		{"provider_slack", "xoxb-1234567890-abcdef"},
		{"url_creds_real", "clone https://alice:s3cr3t@git.example.com:8443/org/repo.git"},
		{"url_creds_dollar_pass", "https://admin:$3cr3tP@ssw0rd@db.internal/prod"},
		{"cli_flag_eq_real", "cmd --token=tok12345"},
		{"cli_flag_space_real", `cmd --password "my secret 99"`},
		{"cli_flag_dollar_bcrypt", "cmd --password '$2b$12$R9h/cIPz0gi.URNNX3kh2OPST9/PgBkqquzi.Ss7KIUgO2t0jWMUW'"},
		{"cli_flag_dollar_leetspeak", `cmd --secret "$uper_s3cr3t_99"`},
	}
	for _, tc := range secrets {
		t.Run("secret_"+tc.name, func(t *testing.T) {
			if !procutil.ContainsProseSecret(tc.in) {
				t.Fatalf("ContainsProseSecret(%q) = false, want true", tc.in)
			}
		})
	}
}

func TestFormatOutputExcerpt(t *testing.T) {
	// 1. ANSI CSI and OSC sequences are stripped completely.
	ansiRaw := "\x1b]0;Window Title\x07\x1b[31;1mERROR\x1b[0m: \x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\ \x1b[?25l日本語🚀"
	gotClean := procutil.FormatOutputExcerpt(ansiRaw, 1024)
	wantClean := "ERROR: link 日本語🚀"
	if gotClean != wantClean || !utf8.ValidString(gotClean) {
		t.Fatalf("FormatOutputExcerpt ANSI clean = %q, want %q", gotClean, wantClean)
	}

	// 2. Non-positive maxBytes returns empty string.
	if got := procutil.FormatOutputExcerpt("hello", 0); got != "" {
		t.Fatalf("FormatOutputExcerpt(maxBytes=0) = %q, want empty", got)
	}
	if got := procutil.FormatOutputExcerpt("hello", -10); got != "" {
		t.Fatalf("FormatOutputExcerpt(maxBytes=-10) = %q, want empty", got)
	}

	// 3. Invalid raw UTF-8 bytes are sanitized to valid UTF-8.
	invalidRaw := "prefix-\xff\xfe-suffix"
	gotValid := procutil.FormatOutputExcerpt(invalidRaw, 128)
	if !utf8.ValidString(gotValid) {
		t.Fatalf("FormatOutputExcerpt did not sanitize invalid UTF-8: %q", gotValid)
	}

	// 4. Head + tail truncation preserves exact marker, valid UTF-8, and len <= maxBytes
	// across multi-byte Japanese (3-byte) and emoji (4-byte) runes at every boundary offset.
	const marker = "\n… [truncated] …\n"
	headPayload := "HEAD-START-" + strings.Repeat("日本🚀", 400)
	midPayload := strings.Repeat("MIDDLE-NOISE-", 600)
	tailPayload := strings.Repeat("語🎉", 400) + "-TAIL-END"
	full := "\x1b[32m" + headPayload + "\x1b[0m" + midPayload + "\x1b[34m" + tailPayload + "\x1b[0m"

	for _, maxBytes := range []int{8192, 256, 255, 254, 253, 64, 63, 62, 61, 25, 21, 10, 3, 2, 1} {
		got := procutil.FormatOutputExcerpt(full, maxBytes)
		if !utf8.ValidString(got) {
			t.Fatalf("maxBytes=%d: invalid UTF-8 result", maxBytes)
		}
		if len(got) > maxBytes {
			t.Fatalf("maxBytes=%d: len(got)=%d exceeds maxBytes", maxBytes, len(got))
		}
		if strings.Contains(got, "\x1b") {
			t.Fatalf("maxBytes=%d: residual ANSI escape found", maxBytes)
		}
		if maxBytes > len(marker)+32 {
			if !strings.Contains(got, marker) {
				t.Fatalf("maxBytes=%d: missing truncation marker in %q", maxBytes, got)
			}
			if !strings.HasPrefix(got, "HEAD-START-") {
				t.Fatalf("maxBytes=%d: missing head prefix, got prefix %q", maxBytes, got[:min(32, len(got))])
			}
			if !strings.HasSuffix(got, "-TAIL-END") {
				t.Fatalf("maxBytes=%d: missing tail suffix, got suffix %q", maxBytes, got[max(0, len(got)-32):])
			}
		}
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

func TestReadSystemPressure(t *testing.T) {
	dir := t.TempDir()
	p, err := procutil.ReadSystemPressure(dir)
	if err != nil {
		t.Fatalf("ReadSystemPressure(%q): %v", dir, err)
	}
	if p.CPUs < 1 || p.CPUs != runtime.NumCPU() {
		t.Fatalf("ReadSystemPressure CPUs = %d, want >= 1 and == %d", p.CPUs, runtime.NumCPU())
	}
	if runtime.GOOS == "linux" {
		if p.MemAvailableBytes == 0 {
			t.Fatal("ReadSystemPressure MemAvailableBytes = 0 on linux, want > 0")
		}
		if p.DiskFreeBytes == 0 {
			t.Fatal("ReadSystemPressure DiskFreeBytes = 0 on linux, want > 0")
		}
		if math.IsNaN(p.LoadAvg1) || math.IsInf(p.LoadAvg1, 0) || p.LoadAvg1 < 0 {
			t.Fatalf("ReadSystemPressure LoadAvg1 = %v, want finite >= 0", p.LoadAvg1)
		}
	}

	// Blank path skips statfs while preserving CPU and memory telemetry.
	pBlank, err := procutil.ReadSystemPressure("   ")
	if err != nil {
		t.Fatalf("ReadSystemPressure(blank): %v", err)
	}
	if pBlank.CPUs < 1 || pBlank.CPUs != runtime.NumCPU() {
		t.Fatalf("ReadSystemPressure(blank) CPUs = %d, want %d", pBlank.CPUs, runtime.NumCPU())
	}
	if pBlank.DiskFreeBytes != 0 {
		t.Fatalf("ReadSystemPressure(blank) DiskFreeBytes = %d, want 0", pBlank.DiskFreeBytes)
	}
	if runtime.GOOS == "linux" && pBlank.MemAvailableBytes == 0 {
		t.Fatal("ReadSystemPressure(blank) MemAvailableBytes = 0 on linux, want > 0")
	}

	// Non-existent path reports statfs error on linux while still returning partial telemetry.
	missingPath := filepath.Join(dir, "does-not-exist")
	pMissing, err := procutil.ReadSystemPressure(missingPath)
	if pMissing.CPUs < 1 || pMissing.CPUs != runtime.NumCPU() {
		t.Fatalf("ReadSystemPressure(missing) CPUs = %d, want %d", pMissing.CPUs, runtime.NumCPU())
	}
	if runtime.GOOS == "linux" {
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadSystemPressure(%q) err = %v, want os.ErrNotExist", missingPath, err)
		}
		if pMissing.DiskFreeBytes != 0 {
			t.Fatalf("ReadSystemPressure(missing) DiskFreeBytes = %d, want 0", pMissing.DiskFreeBytes)
		}
		if pMissing.MemAvailableBytes == 0 {
			t.Fatal("ReadSystemPressure(missing) MemAvailableBytes = 0 on linux, want > 0")
		}
	} else if err != nil {
		t.Fatalf("ReadSystemPressure(missing) on non-linux: %v", err)
	}
}

func writeDatedFile(t *testing.T, path string, data []byte, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("Chtimes(%s): %v", path, err)
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("Stat(%s) mode = %v, want regular file", path, info.Mode())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("ReadFile(%s) = %q, want %q", path, string(got), want)
	}
}

func assertNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Lstat(%s) err = %v, want os.ErrNotExist", path, err)
	}
}

func assertSymlinkExists(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Lstat(%s) mode = %v, want symlink", path, info.Mode())
	}
}

func TestPruneGoBuildCache(t *testing.T) {
	baseDir := t.TempDir()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	maxAge := 7 * 24 * time.Hour
	oldTime := now.Add(-maxAge - time.Hour)
	boundaryTime := now.Add(-maxAge)
	freshTime := now.Add(-time.Hour)

	// 1. Guard/no-op cases: empty path, whitespace path, non-existent path, regular file as cacheDir.
	regularAsDir := filepath.Join(baseDir, "not-a-dir")
	writeDatedFile(t, regularAsDir, []byte("keep-regular"), oldTime)

	noopCases := []struct {
		name     string
		cacheDir string
		maxAge   time.Duration
	}{
		{"empty_path", "", maxAge},
		{"whitespace_path", "   \t ", maxAge},
		{"missing_path", filepath.Join(baseDir, "missing-cache"), maxAge},
		{"regular_file_root", regularAsDir, maxAge},
	}
	for _, tc := range noopCases {
		t.Run(tc.name, func(t *testing.T) {
			files, bytesPruned, err := procutil.PruneGoBuildCache(tc.cacheDir, tc.maxAge, now)
			if err != nil || files != 0 || bytesPruned != 0 {
				t.Fatalf("PruneGoBuildCache(%q, %v) = (%d, %d, %v), want (0, 0, nil)", tc.cacheDir, tc.maxAge, files, bytesPruned, err)
			}
		})
	}
	assertFileContent(t, regularAsDir, "keep-regular")

	// 2. Build realistic cache directory + external symlink targets.
	cacheDir := filepath.Join(baseDir, "go-build")
	outsideDir := filepath.Join(baseDir, "outside")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", cacheDir, err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", outsideDir, err)
	}

	expiredA1 := filepath.Join(cacheDir, "0a", "expired-a1")
	expiredA2 := filepath.Join(cacheDir, "0a", "expired-a2")
	expiredF1 := filepath.Join(cacheDir, "ff", "expired-f1")
	const (
		expiredA1Body = "expired-alpha-1"
		expiredA2Body = "expired-alpha-two-payload"
		expiredF1Body = "expired-ff-entry!!"
	)
	writeDatedFile(t, expiredA1, []byte(expiredA1Body), oldTime)
	writeDatedFile(t, expiredA2, []byte(expiredA2Body), oldTime)
	writeDatedFile(t, expiredF1, []byte(expiredF1Body), oldTime)

	freshA := filepath.Join(cacheDir, "0a", "fresh-a")
	boundaryA := filepath.Join(cacheDir, "0a", "boundary-a")
	freshF := filepath.Join(cacheDir, "ff", "fresh-f")
	nestedInBucket := filepath.Join(cacheDir, "0a", "nested", "old-nested")
	writeDatedFile(t, freshA, []byte("fresh-alpha"), freshTime)
	writeDatedFile(t, boundaryA, []byte("exact-boundary"), boundaryTime)
	writeDatedFile(t, freshF, []byte("fresh-ff"), freshTime)
	writeDatedFile(t, nestedInBucket, []byte("nested-keep"), oldTime)
	if err := os.Chtimes(filepath.Dir(nestedInBucket), oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes(nested dir): %v", err)
	}

	nonHexFile := filepath.Join(cacheDir, "zz", "old-nonhex")
	upperHexFile := filepath.Join(cacheDir, "0B", "old-upper")
	trimTxt := filepath.Join(cacheDir, "trim.txt")
	readme := filepath.Join(cacheDir, "README")
	topHexFile := filepath.Join(cacheDir, "00")
	writeDatedFile(t, nonHexFile, []byte("non-hex-keep"), oldTime)
	writeDatedFile(t, upperHexFile, []byte("upper-hex-keep"), oldTime)
	writeDatedFile(t, trimTxt, []byte("1700000000"), oldTime)
	writeDatedFile(t, readme, []byte("Go build cache"), oldTime)
	writeDatedFile(t, topHexFile, []byte("top-level-regular"), oldTime)

	// Symlinked file inside "0a" pointing to an old external target.
	externalTargetFile := filepath.Join(outsideDir, "external-old.dat")
	writeDatedFile(t, externalTargetFile, []byte("external-target-must-survive"), oldTime)
	symlinkInBucket := filepath.Join(cacheDir, "0a", "link-old")
	if err := os.Symlink(externalTargetFile, symlinkInBucket); err != nil {
		t.Fatalf("Symlink(%s -> %s): %v", symlinkInBucket, externalTargetFile, err)
	}

	// Symlinked bucket dir "ab" pointing to an external dir containing an old file.
	externalBucketDir := filepath.Join(outsideDir, "linked-bucket")
	externalBucketFile := filepath.Join(externalBucketDir, "old-in-linked-bucket.dat")
	writeDatedFile(t, externalBucketFile, []byte("linked-bucket-file-must-survive"), oldTime)
	symlinkBucket := filepath.Join(cacheDir, "ab")
	if err := os.Symlink(externalBucketDir, symlinkBucket); err != nil {
		t.Fatalf("Symlink(%s -> %s): %v", symlinkBucket, externalBucketDir, err)
	}

	// Symlinked cacheDir root pointing to a real cache dir containing an expired regular file.
	linkedRootReal := filepath.Join(outsideDir, "real-linked-cache")
	linkedRootFile := filepath.Join(linkedRootReal, "0a", "expired-under-linked-root")
	writeDatedFile(t, linkedRootFile, []byte("linked-root-file-must-survive"), oldTime)
	symlinkCacheRoot := filepath.Join(baseDir, "cache-root-link")
	if err := os.Symlink(linkedRootReal, symlinkCacheRoot); err != nil {
		t.Fatalf("Symlink(%s -> %s): %v", symlinkCacheRoot, linkedRootReal, err)
	}

	// 3. maxAge <= 0 on populated cacheDir must be a pure no-op with zero deletions.
	for _, badAge := range []time.Duration{0, -time.Second, -maxAge} {
		files, bytesPruned, err := procutil.PruneGoBuildCache(cacheDir, badAge, now)
		if err != nil || files != 0 || bytesPruned != 0 {
			t.Fatalf("PruneGoBuildCache(maxAge=%v) = (%d, %d, %v), want (0, 0, nil)", badAge, files, bytesPruned, err)
		}
	}

	// 4. Symlinked cacheDir root must not be followed or modified.
	if files, bytesPruned, err := procutil.PruneGoBuildCache(symlinkCacheRoot, maxAge, now); err != nil || files != 0 || bytesPruned != 0 {
		t.Fatalf("PruneGoBuildCache(symlinkCacheRoot) = (%d, %d, %v), want (0, 0, nil)", files, bytesPruned, err)
	}
	assertSymlinkExists(t, symlinkCacheRoot)
	assertFileContent(t, linkedRootFile, "linked-root-file-must-survive")

	// 5. Real prune removes ONLY strictly expired regular files inside lowercase 2-hex buckets.
	wantFiles := 3
	wantBytes := int64(len(expiredA1Body) + len(expiredA2Body) + len(expiredF1Body))
	gotFiles, gotBytes, err := procutil.PruneGoBuildCache(cacheDir, maxAge, now)
	if err != nil {
		t.Fatalf("PruneGoBuildCache(%q): %v", cacheDir, err)
	}
	if gotFiles != wantFiles || gotBytes != wantBytes {
		t.Fatalf("PruneGoBuildCache(%q) = (%d files, %d bytes), want (%d files, %d bytes)", cacheDir, gotFiles, gotBytes, wantFiles, wantBytes)
	}

	// Expired regular files inside "0a" and "ff" are gone.
	assertNotExist(t, expiredA1)
	assertNotExist(t, expiredA2)
	assertNotExist(t, expiredF1)

	// Fresh, exact-boundary, nested-dir, non-hex, uppercase-hex, and metadata files are preserved.
	assertFileContent(t, freshA, "fresh-alpha")
	assertFileContent(t, boundaryA, "exact-boundary")
	assertFileContent(t, freshF, "fresh-ff")
	assertFileContent(t, nestedInBucket, "nested-keep")
	assertFileContent(t, nonHexFile, "non-hex-keep")
	assertFileContent(t, upperHexFile, "upper-hex-keep")
	assertFileContent(t, trimTxt, "1700000000")
	assertFileContent(t, readme, "Go build cache")
	assertFileContent(t, topHexFile, "top-level-regular")

	// All symlinks and ALL external symlink targets remain completely untouched.
	assertSymlinkExists(t, symlinkInBucket)
	assertSymlinkExists(t, symlinkBucket)
	assertSymlinkExists(t, symlinkCacheRoot)
	assertFileContent(t, externalTargetFile, "external-target-must-survive")
	assertFileContent(t, externalBucketFile, "linked-bucket-file-must-survive")
	assertFileContent(t, linkedRootFile, "linked-root-file-must-survive")

	// 6. Second prune with the same cutoff is idempotent.
	if files, bytesPruned, err := procutil.PruneGoBuildCache(cacheDir, maxAge, now); err != nil || files != 0 || bytesPruned != 0 {
		t.Fatalf("second PruneGoBuildCache = (%d, %d, %v), want (0, 0, nil)", files, bytesPruned, err)
	}

	// 7. Zero now defaults to current wall clock and prunes an ancient file.
	zeroNowDir := filepath.Join(baseDir, "zero-now-cache")
	ancientFile := filepath.Join(zeroNowDir, "09", "ancient-entry")
	const ancientBody = "ancient-cache-payload"
	writeDatedFile(t, ancientFile, []byte(ancientBody), time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC))
	gotFiles, gotBytes, err = procutil.PruneGoBuildCache(zeroNowDir, 24*time.Hour, time.Time{})
	if err != nil {
		t.Fatalf("PruneGoBuildCache(zero now): %v", err)
	}
	if gotFiles != 1 || gotBytes != int64(len(ancientBody)) {
		t.Fatalf("PruneGoBuildCache(zero now) = (%d, %d), want (1, %d)", gotFiles, gotBytes, len(ancientBody))
	}
	assertNotExist(t, ancientFile)
}

func TestExpandHomePathAndUnsafeCachePruneRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if got := procutil.ExpandHomePath(""); got != "" {
		t.Fatalf("ExpandHomePath(\"\") = %q, want empty", got)
	}
	if got := procutil.ExpandHomePath("~"); got != filepath.Clean(home) {
		t.Fatalf("ExpandHomePath(\"~\") = %q, want %q", got, filepath.Clean(home))
	}
	if got := procutil.ExpandHomePath("~/.cache/tool"); got != filepath.Join(home, ".cache", "tool") {
		t.Fatalf("ExpandHomePath(\"~/.cache/tool\") = %q, want %q", got, filepath.Join(home, ".cache", "tool"))
	}
	if got := procutil.ExpandHomePath("/var/cache/custom/../x"); got != "/var/cache/x" {
		t.Fatalf("ExpandHomePath(abs) = %q, want /var/cache/x", got)
	}

	for _, unsafe := range []string{"", "/", "/etc", "/usr", "/var", "/var/lib", "/home", "/root", "/tmp", home} {
		if !procutil.IsUnsafeCachePruneRoot(unsafe) {
			t.Fatalf("IsUnsafeCachePruneRoot(%q) = false, want true", unsafe)
		}
	}
	for _, safe := range []string{filepath.Join(home, ".cache"), filepath.Join(home, ".cache", "uv"), "/var/cache/ace-lab-test"} {
		if procutil.IsUnsafeCachePruneRoot(safe) {
			t.Fatalf("IsUnsafeCachePruneRoot(%q) = true, want false", safe)
		}
	}
}

func TestPruneCacheDir(t *testing.T) {
	base := t.TempDir()
	cacheDir := filepath.Join(base, "cache-root")
	outside := filepath.Join(base, "outside")

	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	maxAge := 48 * time.Hour
	oldTime := now.Add(-maxAge - time.Minute)
	boundaryTime := now.Add(-maxAge)
	freshTime := now.Add(-time.Hour)

	expiredTop := filepath.Join(cacheDir, "old.tmp")
	expiredNested := filepath.Join(cacheDir, "empty-after", "deep", "stale.bin")
	freshNested := filepath.Join(cacheDir, "keep-dir", "fresh.bin")
	boundaryFile := filepath.Join(cacheDir, "keep-dir", "boundary.bin")
	lockFile := filepath.Join(cacheDir, "sub", "active.lock")
	outsideFile := filepath.Join(outside, "secret.dat")

	writeDatedFile(t, expiredTop, []byte("expired-top"), oldTime)
	writeDatedFile(t, expiredNested, []byte("expired-nested-body"), oldTime)
	writeDatedFile(t, freshNested, []byte("fresh"), freshTime)
	writeDatedFile(t, boundaryFile, []byte("boundary"), boundaryTime)
	writeDatedFile(t, lockFile, []byte("locked"), oldTime)
	writeDatedFile(t, outsideFile, []byte("must-survive"), oldTime)

	symFile := filepath.Join(cacheDir, "link-file")
	if err := os.Symlink(outsideFile, symFile); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	symDir := filepath.Join(cacheDir, "link-dir")
	if err := os.Symlink(outside, symDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	// Unsafe root is rejected with zero side effects.
	if f, b, err := procutil.PruneCacheDir("/", maxAge, now); err == nil || f != 0 || b != 0 {
		t.Fatalf("PruneCacheDir(\"/\") = (%d, %d, %v), want error & (0, 0)", f, b, err)
	}
	// Non-positive maxAge is a no-op.
	if f, b, err := procutil.PruneCacheDir(cacheDir, 0, now); err != nil || f != 0 || b != 0 {
		t.Fatalf("PruneCacheDir(0) = (%d, %d, %v), want (0, 0, nil)", f, b, err)
	}

	wantBytes := int64(len("expired-top") + len("expired-nested-body"))
	gotFiles, gotBytes, err := procutil.PruneCacheDir(cacheDir, maxAge, now)
	if err != nil {
		t.Fatalf("PruneCacheDir: %v", err)
	}
	if gotFiles != 2 || gotBytes != wantBytes {
		t.Fatalf("PruneCacheDir = (%d, %d), want (2, %d)", gotFiles, gotBytes, wantBytes)
	}

	assertNotExist(t, expiredTop)
	assertNotExist(t, expiredNested)
	assertNotExist(t, filepath.Join(cacheDir, "empty-after"))
	// Root directory itself must remain intact.
	if st, serr := os.Stat(cacheDir); serr != nil || !st.IsDir() {
		t.Fatalf("cacheDir root missing after prune: err=%v", serr)
	}
	assertFileContent(t, freshNested, "fresh")
	assertFileContent(t, boundaryFile, "boundary")
	assertFileContent(t, lockFile, "locked")
	assertFileContent(t, outsideFile, "must-survive")
	assertSymlinkExists(t, symFile)
	assertSymlinkExists(t, symDir)
}

func TestPruneOrphanSubdirs(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "orphan-root")
	outside := filepath.Join(base, "outside-target")

	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	maxAge := 24 * time.Hour
	oldTime := now.Add(-maxAge - time.Minute)
	freshTime := now.Add(-time.Hour)

	liveDir := filepath.Join(root, "sess-live")
	writeDatedFile(t, filepath.Join(liveDir, "a.txt"), []byte("live-data"), oldTime)
	if err := os.Chtimes(liveDir, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes liveDir: %v", err)
	}

	expiredOrphan := filepath.Join(root, "sess-expired-ro")
	roSub := filepath.Join(expiredOrphan, "ro-sub")
	roFile := filepath.Join(roSub, "skill.md")
	writeDatedFile(t, roFile, []byte("expired-orphan-bytes"), oldTime)
	if err := os.Chmod(roFile, 0o444); err != nil {
		t.Fatalf("chmod roFile: %v", err)
	}
	if err := os.Chmod(roSub, 0o555); err != nil {
		t.Fatalf("chmod roSub: %v", err)
	}
	if err := os.Chtimes(roSub, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes roSub: %v", err)
	}
	if err := os.Chmod(expiredOrphan, 0o555); err != nil {
		t.Fatalf("chmod expiredOrphan: %v", err)
	}
	if err := os.Chtimes(expiredOrphan, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes expiredOrphan: %v", err)
	}

	freshOrphan := filepath.Join(root, "sess-fresh-orphan")
	writeDatedFile(t, filepath.Join(freshOrphan, "inner", "recent.txt"), []byte("recent"), freshTime)
	if err := os.Chtimes(freshOrphan, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes freshOrphan: %v", err)
	}

	hiddenDir := filepath.Join(root, ".keep-hidden")
	writeDatedFile(t, filepath.Join(hiddenDir, "x.txt"), []byte("hidden"), oldTime)
	if err := os.Chtimes(hiddenDir, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes hiddenDir: %v", err)
	}

	outsideFile := filepath.Join(outside, "external.txt")
	writeDatedFile(t, outsideFile, []byte("external-safe"), oldTime)
	symOrphan := filepath.Join(root, "sess-symlink")
	if err := os.Symlink(outside, symOrphan); err != nil {
		t.Fatalf("symlink orphan: %v", err)
	}

	newest, sz, err := procutil.SubtreeAgeAndBytes(expiredOrphan)
	if err != nil {
		t.Fatalf("SubtreeAgeAndBytes: %v", err)
	}
	if !newest.Equal(oldTime) || sz != int64(len("expired-orphan-bytes")) {
		t.Fatalf("SubtreeAgeAndBytes = (%v, %d), want (%v, %d)", newest, sz, oldTime, len("expired-orphan-bytes"))
	}

	pruned, prunedBytes, err := procutil.PruneOrphanSubdirs(root, map[string]bool{"sess-live": true}, maxAge, now)
	if err != nil {
		t.Fatalf("PruneOrphanSubdirs: %v", err)
	}
	if pruned != 1 || prunedBytes != int64(len("expired-orphan-bytes")) {
		t.Fatalf("PruneOrphanSubdirs = (%d, %d), want (1, %d)", pruned, prunedBytes, len("expired-orphan-bytes"))
	}
	assertNotExist(t, expiredOrphan)
	assertFileContent(t, filepath.Join(liveDir, "a.txt"), "live-data")
	assertFileContent(t, filepath.Join(freshOrphan, "inner", "recent.txt"), "recent")
	assertFileContent(t, filepath.Join(hiddenDir, "x.txt"), "hidden")
	assertFileContent(t, outsideFile, "external-safe")
	assertSymlinkExists(t, symOrphan)
}
