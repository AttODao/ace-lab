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
