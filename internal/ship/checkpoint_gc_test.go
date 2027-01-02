package ship

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
)

func initGCTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	run(nil, "init", "-q")
	run(nil, "config", "user.name", "Test User")
	run(nil, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	run(nil, "add", "README.md")
	run([]string{"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000"}, "commit", "-q", "-m", "initial")
	return dir
}

func createCommitObjectAt(t *testing.T, repoDir string, commitUnix int64, msg string) string {
	t.Helper()
	treeCmd := exec.Command("git", "rev-parse", "HEAD^{tree}")
	treeCmd.Dir = repoDir
	treeOut, err := treeCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD^{tree}: %v\n%s", err, string(treeOut))
	}
	treeSHA := strings.TrimSpace(string(treeOut))

	ts := strconv.FormatInt(commitUnix, 10) + " +0000"
	cmd := exec.Command("git", "commit-tree", treeSHA, "-m", msg)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE="+ts,
		"GIT_COMMITTER_DATE="+ts,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git commit-tree: %v\n%s", err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func updateGitRef(t *testing.T, repoDir, refName, objSHA string) {
	t.Helper()
	cmd := exec.Command("git", "update-ref", refName, objSHA)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref %s %s: %v\n%s", refName, objSHA, err, string(out))
	}
}

func gitRefExists(t *testing.T, repoDir, refName string) bool {
	t.Helper()
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", refName)
	cmd.Dir = repoDir
	return cmd.Run() == nil
}

func TestGCOrphanRefsTriModalAndFailClosedTimestamp(t *testing.T) {
	ctx := context.Background()
	repo := initGCTestGitRepo(t)

	const (
		nowUnix      int64 = 1_700_100_000
		retentionSec int64 = 3600
	)

	// 1. Orphaned commit ref strictly older than retention -> MUST be deleted.
	oldCommit := createCommitObjectAt(t, repo, nowUnix-retentionSec-120, "orphan old")
	refOrphanOld := CheckpointRefPrefix + "sess-orphan/1"
	updateGitRef(t, repo, refOrphanOld, oldCommit)

	// 2. Orphaned commit ref at exact boundary (now - commitUnix == retentionSec) -> MUST be deleted (>=).
	boundaryCommit := createCommitObjectAt(t, repo, nowUnix-retentionSec, "orphan boundary")
	refOrphanBoundary := CheckpointRefPrefix + "sess-orphan/2"
	updateGitRef(t, repo, refOrphanBoundary, boundaryCommit)

	// 3. Orphaned commit ref strictly younger than retention -> MUST be kept.
	freshCommit := createCommitObjectAt(t, repo, nowUnix-retentionSec+1, "orphan fresh")
	refOrphanFresh := CheckpointRefPrefix + "sess-orphan/3"
	updateGitRef(t, repo, refOrphanFresh, freshCommit)

	// 4. Active ref (even though old) with session ID needing safeSID normalization -> MUST be kept.
	activeOldCommit := createCommitObjectAt(t, repo, nowUnix-retentionSec-500, "active old")
	rawActiveSID := "sess:with/unsafe chars"
	refActiveSanitized := CheckpointRefName(rawActiveSID, 1)
	updateGitRef(t, repo, refActiveSanitized, activeOldCommit)

	// 5. Non-commit (tree) ref with empty %(committerdate:unix) -> FAIL-CLOSED, MUST be kept!
	treeCmd := exec.Command("git", "rev-parse", "HEAD^{tree}")
	treeCmd.Dir = repo
	treeOut, err := treeCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("rev-parse tree: %v", err)
	}
	treeSHA := strings.TrimSpace(string(treeOut))
	refTreeObj := CheckpointRefPrefix + "sess-tree/1"
	updateGitRef(t, repo, refTreeObj, treeSHA)

	// 6. Commit with epoch 0 (<= 0) timestamp -> FAIL-CLOSED, MUST be kept!
	epoch0Cmd := exec.Command("git", "hash-object", "-t", "commit", "-w", "--stdin")
	epoch0Cmd.Dir = repo
	epoch0Cmd.Stdin = strings.NewReader("tree " + treeSHA + "\nauthor Test User <test@example.com> 0 +0000\ncommitter Test User <test@example.com> 0 +0000\n\nepoch zero\n")
	epoch0Out, err := epoch0Cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git hash-object epoch0 commit: %v\n%s", err, string(epoch0Out))
	}
	epoch0Commit := strings.TrimSpace(string(epoch0Out))
	refEpoch0 := CheckpointRefPrefix + "sess-epoch0/1"
	updateGitRef(t, repo, refEpoch0, epoch0Commit)

	// 7. Unrelated ref outside refs/ace/cp/ -> MUST never be touched.
	refOutside := "refs/heads/keep-branch"
	updateGitRef(t, repo, refOutside, oldCommit)

	mgr := NewCheckpointManager(nil, t.TempDir(), WithClock(config.NewFakeClock(time.Unix(nowUnix, 0))))
	// Pass raw unsanitized form in activeRefs to verify consistent safeSID normalization.
	activeRefs := map[string]struct{}{
		CheckpointRefPrefix + rawActiveSID + "/1": {},
	}

	deleted, err := mgr.GCOrphanRefs(ctx, repo, activeRefs, retentionSec)
	if err != nil {
		t.Fatalf("GCOrphanRefs: %v", err)
	}

	wantDeleted := []string{refOrphanOld, refOrphanBoundary}
	if len(deleted) != len(wantDeleted) || deleted[0] != wantDeleted[0] || deleted[1] != wantDeleted[1] {
		t.Fatalf("deleted = %v, want %v", deleted, wantDeleted)
	}

	for _, gone := range wantDeleted {
		if gitRefExists(t, repo, gone) {
			t.Fatalf("expected %s deleted, still exists", gone)
		}
	}
	for _, kept := range []string{refOrphanFresh, refActiveSanitized, refTreeObj, refEpoch0, refOutside} {
		if !gitRefExists(t, repo, kept) {
			t.Fatalf("expected %s preserved, was deleted", kept)
		}
	}

	// Boundary: non-git directory and missing path return nil, nil cleanly.
	if got, err := mgr.GCOrphanRefs(ctx, t.TempDir(), activeRefs, retentionSec); err != nil || len(got) != 0 {
		t.Fatalf("non-git dir GCOrphanRefs = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := mgr.GCOrphanRefs(ctx, filepath.Join(t.TempDir(), "does-not-exist"), activeRefs, retentionSec); err != nil || len(got) != 0 {
		t.Fatalf("missing dir GCOrphanRefs = (%v, %v), want (nil, nil)", got, err)
	}

	// Negative: canceled context fails closed with 0 deletions.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := mgr.GCOrphanRefs(cctx, repo, nil, retentionSec); err == nil || len(got) != 0 {
		t.Fatalf("canceled GCOrphanRefs = (%v, %v), want (nil, context.Canceled)", got, err)
	}
	if !gitRefExists(t, repo, refActiveSanitized) {
		t.Fatalf("S9: active ref deleted on canceled context")
	}
}
