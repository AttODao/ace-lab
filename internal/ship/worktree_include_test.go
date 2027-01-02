package ship

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func allowAllAuthorizer() (PathAuthorizer, *[]string) {
	var mu sync.Mutex
	seen := make([]string, 0)
	return func(path string) error {
		mu.Lock()
		seen = append(seen, path)
		mu.Unlock()
		return nil
	}, &seen
}

func makeTestWorktree(t *testing.T, base, repoDir, branchName string) string {
	t.Helper()
	wtDir := filepath.Join(base, "wt-"+branchName)
	runTestGit(t, repoDir, "worktree", "add", "-b", branchName, wtDir, "HEAD")
	return wtDir
}

func assertNoWorktreeIncludeTempFiles(t *testing.T, root string) {
	t.Helper()
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".ace-wtinc-") {
			t.Fatalf("leftover worktreeinclude temp file: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s for temp files: %v", root, err)
	}
}

func TestWorktreeIncludePositiveCopyExtraPatternsAndPermissions(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo")
	initTestRepo(t, repoDir)

	// Configure .gitignore so only ignored local dev files are candidates.
	writeFile(t, filepath.Join(repoDir, ".gitignore"), strings.Join([]string{
		".env.local",
		"config/*.json",
		"local_dir/",
		"extra.local",
		"ignored_unmatched.txt",
	}, "\n")+"\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), strings.Join([]string{
		"# Full line comment",
		"",
		"  .env.local  \r",
		"config/*.json # inline comment\r",
		"local_dir/",
		"app.txt # tracked file must never be copied via gitignored enumeration",
	}, "\n")+"\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "add gitignore and worktreeinclude")

	// Create ignored files in repoRoot with distinct modes (0600 and 0644), applying explicit
	// Chmod so the source permissions are deterministic regardless of the process umask.
	writeFileWithMode := func(rel, body string, perm os.FileMode) {
		p := filepath.Join(repoDir, filepath.FromSlash(rel))
		writeFile(t, p, body, perm)
		if err := os.Chmod(p, perm); err != nil {
			t.Fatalf("chmod %s to %04o: %v", rel, perm, err)
		}
	}
	writeFileWithMode(".env.local", "API_MODE=dev\n", 0o600)
	writeFileWithMode("config/dev.json", "{\"debug\":true}\n", 0o644)
	writeFileWithMode("local_dir/nested/cache.txt", "cached-dev\n", 0o644)
	writeFileWithMode("extra.local", "from-extra-pattern\n", 0o600)
	writeFileWithMode("ignored_unmatched.txt", "should-not-copy\n", 0o644)

	// Modify tracked file in repoRoot to prove tracked files are never overwritten.
	writeFile(t, filepath.Join(repoDir, "app.txt"), "dirty tracked change in main repo\n", 0o644)

	wtDir := makeTestWorktree(t, base, repoDir, "wt-pos")
	auth, seenPaths := allowAllAuthorizer()

	res, err := ApplyWorktreeInclude(ctx, repoDir, wtDir, WorktreeIncludeOptions{
		ExtraPatterns: []string{"extra.local"},
		Authorizer:    auth,
	})
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}

	wantCopied := []string{".env.local", "config/dev.json", "extra.local", "local_dir/nested/cache.txt"}
	if !slices.Equal(res.CopiedFiles, wantCopied) {
		t.Fatalf("CopiedFiles = %v, want %v", res.CopiedFiles, wantCopied)
	}
	if len(res.SkippedSymlinks) != 0 || len(res.SkippedDenied) != 0 ||
		len(res.SkippedOversized) != 0 || len(res.SkippedNonRegular) != 0 {
		t.Fatalf("unexpected skipped entries: %+v", res)
	}

	wantContents := map[string]struct {
		body string
		perm os.FileMode
	}{
		".env.local":                 {"API_MODE=dev\n", 0o600},
		"config/dev.json":            {"{\"debug\":true}\n", 0o644},
		"local_dir/nested/cache.txt": {"cached-dev\n", 0o644},
		"extra.local":                {"from-extra-pattern\n", 0o600},
	}
	var wantTotal int64
	for rel, spec := range wantContents {
		wantTotal += int64(len(spec.body))
		dst := filepath.Join(wtDir, filepath.FromSlash(rel))
		got, rerr := os.ReadFile(dst)
		if rerr != nil {
			t.Fatalf("read copied %s: %v", rel, rerr)
		}
		if string(got) != spec.body {
			t.Fatalf("copied %s content = %q, want %q", rel, string(got), spec.body)
		}
		info, serr := os.Lstat(dst)
		if serr != nil {
			t.Fatalf("lstat copied %s: %v", rel, serr)
		}
		if info.Mode().Perm() != spec.perm {
			t.Fatalf("copied %s perm = %04o, want %04o", rel, info.Mode().Perm(), spec.perm)
		}
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Fatalf("copied %s retained special mode bits: %v", rel, info.Mode())
		}
		// Verify BOTH source and destination paths passed through PathAuthorizer.
		absSrc, aerr := filepath.Abs(filepath.Join(repoDir, filepath.FromSlash(rel)))
		if aerr != nil {
			t.Fatalf("abs src: %v", aerr)
		}
		absDst, aerr := filepath.Abs(dst)
		if aerr != nil {
			t.Fatalf("abs dst: %v", aerr)
		}
		if !slices.Contains(*seenPaths, absSrc) || !slices.Contains(*seenPaths, absDst) {
			t.Fatalf("authorizer did not inspect both src=%s and dst=%s; seen=%v", absSrc, absDst, *seenPaths)
		}
	}
	if res.TotalBytes != wantTotal {
		t.Fatalf("TotalBytes = %d, want %d", res.TotalBytes, wantTotal)
	}

	// Unmatched ignored file must not exist; tracked app.txt must retain HEAD contents.
	if _, err := os.Lstat(filepath.Join(wtDir, "ignored_unmatched.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unmatched ignored file copied: err=%v", err)
	}
	if gotApp, err := os.ReadFile(filepath.Join(wtDir, "app.txt")); err != nil || string(gotApp) != "initial line\n" {
		t.Fatalf("tracked app.txt mutated: got %q err=%v", string(gotApp), err)
	}
	assertNoWorktreeIncludeTempFiles(t, wtDir)
}

func TestWorktreeIncludeSanitizeModeStripsSetuidSetgid(t *testing.T) {
	if got := sanitizeWorktreeIncludeMode(0o600 | os.ModeSetuid | os.ModeSetgid | os.ModeSticky); got != 0o600 {
		t.Fatalf("sanitizeWorktreeIncludeMode(0600+special) = %04o, want 0600", got)
	}
	if got := sanitizeWorktreeIncludeMode(0o664 | os.ModeSetgid); got != 0o644 {
		t.Fatalf("sanitizeWorktreeIncludeMode(0664+setgid) = %04o, want 0644", got)
	}
	if got := sanitizeWorktreeIncludeMode(0); got != 0o644 {
		t.Fatalf("sanitizeWorktreeIncludeMode(0) = %04o, want 0644", got)
	}
}

func TestWorktreeIncludeSymlinkFileParentDirAndConfigRejected(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	outsideDir := filepath.Join(base, "outside")
	outsideSecret := filepath.Join(outsideDir, "secret.env")
	writeFile(t, outsideSecret, "OUTSIDE_SECRET_DATA\n", 0o600)

	repoDir := filepath.Join(base, "repo")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), strings.Join([]string{
		"ok.env",
		"file_link.env",
		"dir_link",
		"nested/parent_link",
		"dst_escape/target.env",
	}, "\n")+"\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), strings.Join([]string{
		"ok.env",
		"file_link.env",
		"dir_link/**",
		"nested/parent_link/secret.env",
		"dst_escape/target.env",
	}, "\n")+"\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "configure symlink test")

	writeFile(t, filepath.Join(repoDir, "ok.env"), "SAFE=1\n", 0o600)
	if err := os.Symlink(outsideSecret, filepath.Join(repoDir, "file_link.env")); err != nil {
		t.Fatalf("symlink file_link.env: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "dir_link")); err != nil {
		t.Fatalf("symlink dir_link: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "nested"), 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "nested", "parent_link")); err != nil {
		t.Fatalf("symlink nested/parent_link: %v", err)
	}
	// Real ignored file in repoRoot, but worktreePath/dst_escape will be a symlink to outsideDir.
	writeFile(t, filepath.Join(repoDir, "dst_escape", "target.env"), "OVERWRITE_ATTEMPT\n", 0o644)

	wtDir := makeTestWorktree(t, base, repoDir, "wt-sym")
	if err := os.Symlink(outsideDir, filepath.Join(wtDir, "dst_escape")); err != nil {
		t.Fatalf("symlink dst_escape in worktree: %v", err)
	}

	auth, _ := allowAllAuthorizer()
	res, err := ApplyWorktreeInclude(ctx, repoDir, wtDir, WorktreeIncludeOptions{Authorizer: auth})
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude: %v", err)
	}

	if !slices.Equal(res.CopiedFiles, []string{"ok.env"}) {
		t.Fatalf("CopiedFiles = %v, want [ok.env]", res.CopiedFiles)
	}
	wantSkippedSymlinks := []string{"dir_link", "dst_escape/target.env", "file_link.env", "nested/parent_link"}
	if !slices.Equal(res.SkippedSymlinks, wantSkippedSymlinks) {
		t.Fatalf("SkippedSymlinks = %v, want %v", res.SkippedSymlinks, wantSkippedSymlinks)
	}
	if res.TotalBytes != int64(len("SAFE=1\n")) {
		t.Fatalf("TotalBytes = %d, want %d", res.TotalBytes, len("SAFE=1\n"))
	}

	// S9: verify zero files leaked to destination or outsideDir.
	for _, bad := range []string{"file_link.env", "dir_link", "nested/parent_link"} {
		if _, lerr := os.Lstat(filepath.Join(wtDir, filepath.FromSlash(bad))); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("forbidden symlink path %s appeared in worktree: err=%v", bad, lerr)
		}
	}
	if _, lerr := os.Lstat(filepath.Join(outsideDir, "target.env")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("destination symlink escape wrote into outsideDir: err=%v", lerr)
	}

	// Direct ancestor-component symlink check when a nested path under a symlinked parent dir is supplied.
	wtDirect := makeTestWorktree(t, base, repoDir, "wt-sym-ancestor")
	directRes, derr := applyWorktreeIncludeCandidates(
		ctx, repoDir, wtDirect,
		[]string{"dir_link/**"},
		[]string{"dir_link/secret.env"},
		WorktreeIncludeOptions{Authorizer: auth},
	)
	if derr != nil {
		t.Fatalf("applyWorktreeIncludeCandidates: %v", derr)
	}
	if len(directRes.CopiedFiles) != 0 || directRes.TotalBytes != 0 {
		t.Fatalf("expected 0 copied for symlink parent dir, got %+v", directRes)
	}
	if !slices.Equal(directRes.SkippedSymlinks, []string{"dir_link/secret.env"}) {
		t.Fatalf("SkippedSymlinks = %v, want [dir_link/secret.env]", directRes.SkippedSymlinks)
	}
	if _, lerr := os.Lstat(filepath.Join(wtDirect, "dir_link")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("symlink parent dir created in worktree: err=%v", lerr)
	}

	// Symlinked .worktreeinclude config file itself MUST be rejected with ErrUnsafePath and 0 files copied.
	symCfgRepo := filepath.Join(base, "sym-cfg-repo")
	initTestRepo(t, symCfgRepo)
	externalCfg := filepath.Join(outsideDir, "evil-worktreeinclude")
	writeFile(t, externalCfg, "ok.env\n", 0o644)
	writeFile(t, filepath.Join(symCfgRepo, ".gitignore"), "ok.env\n", 0o644)
	runTestGit(t, symCfgRepo, "add", ".gitignore")
	runTestGit(t, symCfgRepo, "commit", "-m", "gitignore")
	writeFile(t, filepath.Join(symCfgRepo, "ok.env"), "SHOULD_NOT_COPY\n", 0o600)
	if err := os.Symlink(externalCfg, filepath.Join(symCfgRepo, WorktreeIncludeFileName)); err != nil {
		t.Fatalf("symlink .worktreeinclude: %v", err)
	}
	symCfgWT := makeTestWorktree(t, base, symCfgRepo, "wt-symcfg")
	if _, err := ApplyWorktreeInclude(ctx, symCfgRepo, symCfgWT, WorktreeIncludeOptions{Authorizer: auth}); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath for symlinked .worktreeinclude, got %v", err)
	}
	if _, lerr := os.Lstat(filepath.Join(symCfgWT, "ok.env")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("ok.env was copied despite symlinked .worktreeinclude: err=%v", lerr)
	}
}

func TestWorktreeIncludeFIFONonRegularSkipped(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo-fifo")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), "good.env\npipe.env\ndst_pipe.env\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), "*.env\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "fifo setup")

	writeFile(t, filepath.Join(repoDir, "good.env"), "GOOD=1\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "dst_pipe.env"), "DST_PIPE_SRC=1\n", 0o600)
	pipeSrc := filepath.Join(repoDir, "pipe.env")
	if err := syscall.Mkfifo(pipeSrc, 0o600); err != nil {
		t.Fatalf("mkfifo pipe.env: %v", err)
	}

	wtDir := makeTestWorktree(t, base, repoDir, "wt-fifo")
	if err := syscall.Mkfifo(filepath.Join(wtDir, "dst_pipe.env"), 0o600); err != nil {
		t.Fatalf("mkfifo dst_pipe.env in worktree: %v", err)
	}

	auth, _ := allowAllAuthorizer()
	res, err := ApplyWorktreeInclude(ctx, repoDir, wtDir, WorktreeIncludeOptions{Authorizer: auth})
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude with FIFO: %v", err)
	}
	if !slices.Equal(res.CopiedFiles, []string{"good.env"}) {
		t.Fatalf("CopiedFiles = %v, want [good.env]", res.CopiedFiles)
	}
	// Destination FIFO is caught and recorded in SkippedNonRegular without blocking or overwriting.
	if !slices.Equal(res.SkippedNonRegular, []string{"dst_pipe.env"}) {
		t.Fatalf("SkippedNonRegular = %v, want [dst_pipe.env]", res.SkippedNonRegular)
	}
	if _, lerr := os.Lstat(filepath.Join(wtDir, "pipe.env")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("FIFO pipe.env should not exist in worktree: err=%v", lerr)
	}

	// Source-side FIFO candidate path (bypassing git ls-files's own FIFO filter) must be caught
	// by os.Lstat and recorded in SkippedNonRegular without blocking or creating destination files.
	wtDirect := makeTestWorktree(t, base, repoDir, "wt-fifo-direct")
	directRes, derr := applyWorktreeIncludeCandidates(
		ctx, repoDir, wtDirect,
		[]string{"*.env"},
		[]string{"good.env", "pipe.env"},
		WorktreeIncludeOptions{Authorizer: auth},
	)
	if derr != nil {
		t.Fatalf("applyWorktreeIncludeCandidates with FIFO: %v", derr)
	}
	if !slices.Equal(directRes.CopiedFiles, []string{"good.env"}) {
		t.Fatalf("direct CopiedFiles = %v, want [good.env]", directRes.CopiedFiles)
	}
	if !slices.Equal(directRes.SkippedNonRegular, []string{"pipe.env"}) {
		t.Fatalf("direct SkippedNonRegular = %v, want [pipe.env]", directRes.SkippedNonRegular)
	}
	if _, lerr := os.Lstat(filepath.Join(wtDirect, "pipe.env")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("direct FIFO pipe.env should not exist in worktree: err=%v", lerr)
	}

	// Simulated TOCTOU FIFO swap: expected FileInfo is regular, actual path is a FIFO.
	// OpenFileNoFollowReadOnly uses O_NONBLOCK so open never blocks, and post-open f.Stat catches non-regular.
	goodInfo, serr := os.Lstat(filepath.Join(repoDir, "good.env"))
	if serr != nil {
		t.Fatalf("lstat good.env: %v", serr)
	}
	_, _, swapStatus, swapErr := readWorktreeIncludeSource(pipeSrc, goodInfo, DefaultWorktreeIncludeMaxFileBytes, DefaultWorktreeIncludeMaxTotalBytes)
	if swapErr != nil {
		t.Fatalf("readWorktreeIncludeSource TOCTOU FIFO swap err = %v, want nil", swapErr)
	}
	if swapStatus != entryNonRegular {
		t.Fatalf("readWorktreeIncludeSource TOCTOU FIFO swap status = %v, want entryNonRegular", swapStatus)
	}

	// Simulated TOCTOU inode identity swap between two regular files must fail with ErrUnsafePath.
	_, _, _, idErr := readWorktreeIncludeSource(filepath.Join(repoDir, "dst_pipe.env"), goodInfo, DefaultWorktreeIncludeMaxFileBytes, DefaultWorktreeIncludeMaxTotalBytes)
	if !errors.Is(idErr, ErrUnsafePath) {
		t.Fatalf("readWorktreeIncludeSource inode swap err = %v, want ErrUnsafePath", idErr)
	}

	// Non-regular .worktreeinclude (FIFO) must be rejected with ErrUnsafePath without blocking.
	fifoCfgRepo := filepath.Join(base, "repo-fifo-cfg")
	initTestRepo(t, fifoCfgRepo)
	if err := syscall.Mkfifo(filepath.Join(fifoCfgRepo, WorktreeIncludeFileName), 0o600); err != nil {
		t.Fatalf("mkfifo .worktreeinclude: %v", err)
	}
	if _, err := ParseWorktreeIncludePatterns(fifoCfgRepo, nil); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("FIFO .worktreeinclude err = %v, want ErrUnsafePath", err)
	}
}

func TestWorktreeIncludeAuthorizerDenialAndNilFailClosed(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo-auth")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), ".env.dev\n.env.prod\ndst_denied.env\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), "*.env*\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "auth setup")

	writeFile(t, filepath.Join(repoDir, ".env.dev"), "DEV=ok\n", 0o600)
	writeFile(t, filepath.Join(repoDir, ".env.prod"), "PROD_SECRET=topsecret\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "dst_denied.env"), "DST_DENIED=secret\n", 0o600)

	// 1. Fail-closed when Authorizer is nil and matching candidates exist (S9: 0 bytes written).
	wtNil := makeTestWorktree(t, base, repoDir, "wt-nil-auth")
	nilRes, nilErr := ApplyWorktreeInclude(ctx, repoDir, wtNil, WorktreeIncludeOptions{Authorizer: nil})
	if !errors.Is(nilErr, ErrWorktreeIncludeNilAuthorizer) {
		t.Fatalf("nil Authorizer error = %v, want ErrWorktreeIncludeNilAuthorizer", nilErr)
	}
	if len(nilRes.CopiedFiles) != 0 || nilRes.TotalBytes != 0 {
		t.Fatalf("nil Authorizer result must be empty, got %+v", nilRes)
	}
	for _, rel := range []string{".env.dev", ".env.prod", "dst_denied.env"} {
		if _, lerr := os.Lstat(filepath.Join(wtNil, rel)); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("nil Authorizer wrote %s: err=%v", rel, lerr)
		}
	}

	// 2. Boundary: nil Authorizer succeeds cleanly when 0 matching candidates exist.
	wtNoMatch := makeTestWorktree(t, base, repoDir, "wt-nil-nomatch")
	noMatchRepo := filepath.Join(base, "repo-nomatch")
	initTestRepo(t, noMatchRepo)
	writeFile(t, filepath.Join(noMatchRepo, ".worktreeinclude"), "*.nevermatches\n", 0o644)
	runTestGit(t, noMatchRepo, "add", ".worktreeinclude")
	runTestGit(t, noMatchRepo, "commit", "-m", "nomatch")
	emptyRes, emptyErr := ApplyWorktreeInclude(ctx, noMatchRepo, wtNoMatch, WorktreeIncludeOptions{Authorizer: nil})
	if emptyErr != nil {
		t.Fatalf("nil Authorizer with 0 matches failed: %v", emptyErr)
	}
	if len(emptyRes.CopiedFiles) != 0 || emptyRes.TotalBytes != 0 {
		t.Fatalf("unexpected non-empty result with 0 matches: %+v", emptyRes)
	}

	// 3. Selective PathAuthorizer denial on both source (.env.prod) and destination (dst_denied.env).
	wtDeny := makeTestWorktree(t, base, repoDir, "wt-deny")
	absWT, err := filepath.Abs(wtDeny)
	if err != nil {
		t.Fatalf("abs wtDeny: %v", err)
	}
	var authCalls int
	denyErr := errors.New("policy: denied secret")
	auth := func(p string) error {
		authCalls++
		if filepath.Base(p) == ".env.prod" {
			return denyErr
		}
		if strings.HasPrefix(p, absWT+string(filepath.Separator)) && filepath.Base(p) == "dst_denied.env" {
			return denyErr
		}
		return nil
	}

	res, err := ApplyWorktreeInclude(ctx, repoDir, wtDeny, WorktreeIncludeOptions{Authorizer: auth})
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude with selective authorizer: %v", err)
	}
	if !slices.Equal(res.CopiedFiles, []string{".env.dev"}) {
		t.Fatalf("CopiedFiles = %v, want [.env.dev]", res.CopiedFiles)
	}
	if !slices.Equal(res.SkippedDenied, []string{".env.prod", "dst_denied.env"}) {
		t.Fatalf("SkippedDenied = %v, want [.env.prod dst_denied.env]", res.SkippedDenied)
	}
	if res.TotalBytes != int64(len("DEV=ok\n")) {
		t.Fatalf("TotalBytes = %d, want %d", res.TotalBytes, len("DEV=ok\n"))
	}
	// .env.dev (src+dst=2), .env.prod (src denied=1), dst_denied.env (src ok + dst denied=2) => 5 calls.
	if authCalls != 5 {
		t.Fatalf("authCalls = %d, want 5", authCalls)
	}
	for _, denied := range []string{".env.prod", "dst_denied.env"} {
		if _, lerr := os.Lstat(filepath.Join(wtDeny, denied)); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("denied file %s written to worktree: err=%v", denied, lerr)
		}
	}
	assertNoWorktreeIncludeTempFiles(t, wtDeny)
}

func TestWorktreeIncludeSizeAndFileCountCaps(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo-caps")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), "*.dat\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), "*.dat\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "caps setup")

	// Exact per-file boundary: 100 bytes allowed, 101 bytes rejected; total cap 150 bytes.
	writeFile(t, filepath.Join(repoDir, "a_exact.dat"), string(bytes.Repeat([]byte("A"), 100)), 0o644)
	writeFile(t, filepath.Join(repoDir, "b_over_file.dat"), string(bytes.Repeat([]byte("B"), 101)), 0o644)
	writeFile(t, filepath.Join(repoDir, "c_fits_total.dat"), string(bytes.Repeat([]byte("C"), 50)), 0o644)
	writeFile(t, filepath.Join(repoDir, "d_over_total.dat"), "X", 0o644)

	wtCaps := makeTestWorktree(t, base, repoDir, "wt-caps")
	auth, _ := allowAllAuthorizer()
	res, err := ApplyWorktreeInclude(ctx, repoDir, wtCaps, WorktreeIncludeOptions{
		MaxFileBytes:  100,
		MaxTotalBytes: 150,
		MaxFiles:      10,
		Authorizer:    auth,
	})
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude caps: %v", err)
	}
	if !slices.Equal(res.CopiedFiles, []string{"a_exact.dat", "c_fits_total.dat"}) {
		t.Fatalf("CopiedFiles = %v, want [a_exact.dat c_fits_total.dat]", res.CopiedFiles)
	}
	if !slices.Equal(res.SkippedOversized, []string{"b_over_file.dat", "d_over_total.dat"}) {
		t.Fatalf("SkippedOversized = %v, want [b_over_file.dat d_over_total.dat]", res.SkippedOversized)
	}
	if res.TotalBytes != 150 {
		t.Fatalf("TotalBytes = %d, want 150", res.TotalBytes)
	}
	for _, skipped := range []string{"b_over_file.dat", "d_over_total.dat"} {
		if _, lerr := os.Lstat(filepath.Join(wtCaps, skipped)); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("oversized file %s left partial/written artifact: err=%v", skipped, lerr)
		}
	}

	// Exact MaxFiles boundary: allow only 1 file.
	wtCount := makeTestWorktree(t, base, repoDir, "wt-maxfiles")
	cntRes, err := ApplyWorktreeInclude(ctx, repoDir, wtCount, WorktreeIncludeOptions{
		MaxFileBytes:  100,
		MaxTotalBytes: 1000,
		MaxFiles:      1,
		Authorizer:    auth,
	})
	if err != nil {
		t.Fatalf("ApplyWorktreeInclude maxFiles: %v", err)
	}
	if !slices.Equal(cntRes.CopiedFiles, []string{"a_exact.dat"}) {
		t.Fatalf("MaxFiles=1 CopiedFiles = %v, want [a_exact.dat]", cntRes.CopiedFiles)
	}
	if !slices.Equal(cntRes.SkippedOversized, []string{"b_over_file.dat", "c_fits_total.dat", "d_over_total.dat"}) {
		t.Fatalf("MaxFiles=1 SkippedOversized = %v, want [b_over_file.dat c_fits_total.dat d_over_total.dat]", cntRes.SkippedOversized)
	}
	if cntRes.TotalBytes != 100 {
		t.Fatalf("MaxFiles=1 TotalBytes = %d, want 100", cntRes.TotalBytes)
	}
	if _, lerr := os.Lstat(filepath.Join(wtCount, "c_fits_total.dat")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("file beyond MaxFiles was written: err=%v", lerr)
	}

	// Negative limits rejected cleanly.
	if _, err := ApplyWorktreeInclude(ctx, repoDir, wtCount, WorktreeIncludeOptions{MaxFileBytes: -1, Authorizer: auth}); err == nil {
		t.Fatal("expected error for negative MaxFileBytes")
	}
}

func TestWorktreeIncludeRejectsEscapingAndMaliciousPatterns(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	badPatterns := []struct {
		name string
		pat  string
	}{
		{name: "parent_traversal_prefix", pat: "../secret.env"},
		{name: "parent_traversal_nested", pat: "sub/../../secret.env"},
		{name: "bare_dotdot", pat: ".."},
		{name: "escaped_dotdot", pat: `\.\./secret.env`},
		{name: "absolute_path", pat: "/etc/passwd"},
		{name: "nul_byte", pat: ".env\x00.local"},
		{name: "zero_width_space", pat: ".env\u200b.local"},
		{name: "bidi_override", pat: "\u202e.env.local"},
		{name: "unicode_tag", pat: ".env\U000E0001.local"},
		{name: "control_char", pat: ".env\x07.local"},
		{name: "malformed_glob_class", pat: "[unclosed"},
		{name: "invalid_utf8", pat: ".env\xff.local"},
	}

	repoDir := filepath.Join(base, "repo-badpat")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), ".env.local\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore")
	runTestGit(t, repoDir, "commit", "-m", "gitignore")
	writeFile(t, filepath.Join(repoDir, ".env.local"), "SHOULD_NOT_COPY\n", 0o600)
	wtDir := makeTestWorktree(t, base, repoDir, "wt-badpat")
	auth, _ := allowAllAuthorizer()

	for _, tc := range badPatterns {
		t.Run("extra/"+tc.name, func(t *testing.T) {
			if _, err := ParseWorktreeIncludePatterns(repoDir, []string{tc.pat}); !errors.Is(err, ErrInvalidWorktreeIncludePattern) {
				t.Fatalf("ParseWorktreeIncludePatterns(%q) err = %v, want ErrInvalidWorktreeIncludePattern", tc.pat, err)
			}
			res, err := ApplyWorktreeInclude(ctx, repoDir, wtDir, WorktreeIncludeOptions{
				ExtraPatterns: []string{".env.local", tc.pat},
				Authorizer:    auth,
			})
			if !errors.Is(err, ErrInvalidWorktreeIncludePattern) {
				t.Fatalf("ApplyWorktreeInclude(%q) err = %v, want ErrInvalidWorktreeIncludePattern", tc.pat, err)
			}
			if len(res.CopiedFiles) != 0 || res.TotalBytes != 0 {
				t.Fatalf("expected 0 side effects on bad pattern %q, got %+v", tc.pat, res)
			}
			if _, lerr := os.Lstat(filepath.Join(wtDir, ".env.local")); !errors.Is(lerr, os.ErrNotExist) {
				t.Fatalf(".env.local written despite invalid pattern %q: err=%v", tc.pat, lerr)
			}
		})

		t.Run("file/"+tc.name, func(t *testing.T) {
			fileRepo := filepath.Join(base, "file-bad-"+tc.name)
			initTestRepo(t, fileRepo)
			writeFile(t, filepath.Join(fileRepo, WorktreeIncludeFileName), ".env.local\n"+tc.pat+"\n", 0o644)
			if _, err := ParseWorktreeIncludePatterns(fileRepo, nil); !errors.Is(err, ErrInvalidWorktreeIncludePattern) {
				t.Fatalf("ParseWorktreeIncludePatterns file(%q) err = %v, want ErrInvalidWorktreeIncludePattern", tc.pat, err)
			}
		})
	}
}

func TestWorktreeIncludePreparePromotedWorktreeWithOptionsIntegration(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo-promote")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), strings.Join([]string{
		".env.local",
		".env.secret",
		"evil_link.env",
		"extra.cfg",
	}, "\n")+"\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), "*.env*\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "promote worktreeinclude setup")

	outsideSecret := filepath.Join(base, "outside-promote-secret.txt")
	writeFile(t, outsideSecret, "OUTSIDE_LEAK\n", 0o600)
	writeFile(t, filepath.Join(repoDir, ".env.local"), "LOCAL_PORT=8080\n", 0o600)
	writeFile(t, filepath.Join(repoDir, ".env.secret"), "DENIED_TOKEN=xyz\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "extra.cfg"), "feature=on\n", 0o644)
	if err := os.Symlink(outsideSecret, filepath.Join(repoDir, "evil_link.env")); err != nil {
		t.Fatalf("symlink evil_link.env: %v", err)
	}

	scratchDir := filepath.Join(base, "scratch", "sess-wtinc")
	writeFile(t, filepath.Join(scratchDir, "plan.md"), "# Plan\n", 0o644)
	if err := os.Symlink(outsideSecret, filepath.Join(scratchDir, "scratch_link")); err != nil {
		t.Fatalf("symlink scratch_link: %v", err)
	}

	worktreesRoot := filepath.Join(base, "data", "worktrees")
	auth := func(p string) error {
		if filepath.Base(p) == ".env.secret" {
			return errors.New("policy: secret denied")
		}
		return nil
	}

	res, err := PreparePromotedWorktreeWithOptions(
		ctx, repoDir, worktreesRoot, "proj1", "sess-wtinc", scratchDir,
		PromoteOptions{
			WorktreeInclude: &WorktreeIncludeOptions{
				ExtraPatterns: []string{"extra.cfg"},
				Authorizer:    auth,
			},
		},
	)
	if err != nil {
		t.Fatalf("PreparePromotedWorktreeWithOptions: %v", err)
	}

	if res.Branch != "ace/sess-wtinc" {
		t.Fatalf("Branch = %q, want ace/sess-wtinc", res.Branch)
	}
	if !slices.Equal(res.ImportedFiles, []string{"plan.md"}) {
		t.Fatalf("ImportedFiles = %v, want [plan.md]", res.ImportedFiles)
	}
	if !slices.Equal(res.CopiedFiles, []string{".env.local", "extra.cfg"}) {
		t.Fatalf("CopiedFiles = %v, want [.env.local extra.cfg]", res.CopiedFiles)
	}
	if !slices.Equal(res.SkippedDenied, []string{".env.secret"}) {
		t.Fatalf("SkippedDenied = %v, want [.env.secret]", res.SkippedDenied)
	}
	if !slices.Equal(res.SkippedSymlinks, []string{"evil_link.env", "scratch_link"}) {
		t.Fatalf("SkippedSymlinks = %v, want [evil_link.env scratch_link]", res.SkippedSymlinks)
	}
	wantBytes := int64(len("LOCAL_PORT=8080\n") + len("feature=on\n"))
	if res.WorktreeIncludeBytes != wantBytes {
		t.Fatalf("WorktreeIncludeBytes = %d, want %d", res.WorktreeIncludeBytes, wantBytes)
	}

	if got, rerr := os.ReadFile(filepath.Join(res.WorktreePath, ".env.local")); rerr != nil || string(got) != "LOCAL_PORT=8080\n" {
		t.Fatalf(".env.local = %q err=%v", string(got), rerr)
	}
	if got, rerr := os.ReadFile(filepath.Join(res.WorktreePath, "extra.cfg")); rerr != nil || string(got) != "feature=on\n" {
		t.Fatalf("extra.cfg = %q err=%v", string(got), rerr)
	}
	if _, lerr := os.Lstat(filepath.Join(res.WorktreePath, ".env.secret")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("denied .env.secret appeared in promoted worktree: err=%v", lerr)
	}
	if _, lerr := os.Lstat(filepath.Join(res.WorktreePath, "evil_link.env")); !errors.Is(lerr, os.ErrNotExist) {
		t.Fatalf("symlink evil_link.env appeared in promoted worktree: err=%v", lerr)
	}

	// Empty scratchDir still applies WorktreeInclude cleanly.
	resNoScratch, err := PreparePromotedWorktreeWithOptions(
		ctx, repoDir, worktreesRoot, "proj1", "sess-wtinc-noscratch", "",
		PromoteOptions{
			WorktreeInclude: &WorktreeIncludeOptions{
				Authorizer: auth,
			},
		},
	)
	if err != nil {
		t.Fatalf("PreparePromotedWorktreeWithOptions (empty scratch): %v", err)
	}
	if !slices.Equal(resNoScratch.CopiedFiles, []string{".env.local"}) {
		t.Fatalf("empty scratch CopiedFiles = %v, want [.env.local]", resNoScratch.CopiedFiles)
	}
	if !slices.Equal(resNoScratch.SkippedDenied, []string{".env.secret"}) {
		t.Fatalf("empty scratch SkippedDenied = %v, want [.env.secret]", resNoScratch.SkippedDenied)
	}
	if !slices.Equal(resNoScratch.SkippedSymlinks, []string{"evil_link.env"}) {
		t.Fatalf("empty scratch SkippedSymlinks = %v, want [evil_link.env]", resNoScratch.SkippedSymlinks)
	}

	// Nil authorizer fails closed via PreparePromotedWorktreeWithOptions when candidates match.
	if _, err := PreparePromotedWorktreeWithOptions(
		ctx, repoDir, worktreesRoot, "proj1", "sess-wtinc-nil", "",
		PromoteOptions{WorktreeInclude: &WorktreeIncludeOptions{Authorizer: nil}},
	); !errors.Is(err, ErrWorktreeIncludeNilAuthorizer) {
		t.Fatalf("expected ErrWorktreeIncludeNilAuthorizer, got %v", err)
	}
}

func TestWorktreeIncludeContextCancellation(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo-cancel")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), "*.env\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), "*.env\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "cancel test setup")
	writeFile(t, filepath.Join(repoDir, "a.env"), "A=1\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "b.env"), "B=2\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "c.env"), "C=3\n", 0o600)

	t.Run("pre_canceled_context_returns_immediately_with_zero_copies", func(t *testing.T) {
		wtDir := makeTestWorktree(t, base, repoDir, "wt-pre-cancel")
		preCtx, cancel := context.WithCancel(ctx)
		cancel()

		auth, seen := allowAllAuthorizer()
		res, err := applyWorktreeIncludeCandidates(
			preCtx, repoDir, wtDir,
			[]string{"*.env"},
			[]string{"a.env", "b.env", "c.env"},
			WorktreeIncludeOptions{Authorizer: auth},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(res.CopiedFiles) != 0 || res.TotalBytes != 0 {
			t.Fatalf("expected 0 copied files on pre-canceled ctx, got %+v", res)
		}
		if len(*seen) != 0 {
			t.Fatalf("expected 0 authorizer calls on pre-canceled ctx, got %d", len(*seen))
		}
		for _, f := range []string{"a.env", "b.env", "c.env"} {
			if _, serr := os.Lstat(filepath.Join(wtDir, f)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("unexpected file %s written on pre-canceled ctx: err=%v", f, serr)
			}
		}
		assertNoWorktreeIncludeTempFiles(t, wtDir)
	})

	t.Run("mid_loop_cancellation_stops_remaining_copies", func(t *testing.T) {
		wtDir := makeTestWorktree(t, base, repoDir, "wt-mid-cancel")
		midCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var authCalls int
		res, err := ApplyWorktreeInclude(midCtx, repoDir, wtDir, WorktreeIncludeOptions{
			Authorizer: func(p string) error {
				authCalls++
				if filepath.Base(p) == "a.env" {
					cancel()
				}
				return nil
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !slices.Equal(res.CopiedFiles, []string{"a.env"}) {
			t.Fatalf("CopiedFiles = %v, want [a.env]", res.CopiedFiles)
		}
		if authCalls != 2 {
			t.Fatalf("expected 2 authorizer calls (src+dst of a.env) before cancel, got %d", authCalls)
		}
		for _, f := range []string{"b.env", "c.env"} {
			if _, serr := os.Lstat(filepath.Join(wtDir, f)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("file %s should not be copied after ctx cancel: err=%v", f, serr)
			}
		}
		assertNoWorktreeIncludeTempFiles(t, wtDir)
	})
}
