package ship

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
)

func isolateEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, kv := range []struct{ k, sub string }{
		{"HOME", "home"},
		{"XDG_CONFIG_HOME", "cfg"},
		{"XDG_DATA_HOME", "data"},
		{"XDG_RUNTIME_DIR", "run"},
	} {
		dir := filepath.Join(base, kv.sub)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		t.Setenv(kv.k, dir)
	}
	return base
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=file")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runTestGit(t, dir, "init", "-b", "main")
	runTestGit(t, dir, "config", "user.email", "test@ace-lab.local")
	runTestGit(t, dir, "config", "user.name", "ace-lab-test")
	writeFile(t, filepath.Join(dir, "app.txt"), "initial line\n", 0o644)
	runTestGit(t, dir, "add", "app.txt")
	runTestGit(t, dir, "commit", "-m", "initial commit")
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func openTestStore(t *testing.T, base string, clock config.Clock) *db.Store {
	t.Helper()
	bs, err := blobs.NewStore(filepath.Join(base, "data", "blobs"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	store, err := db.Open(context.Background(), filepath.Join(base, "data", "db", "core.db"), bs, db.WithClock(clock))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	return store
}

func seedProjectAndSession(t *testing.T, store *db.Store, projID, mono, sessID, wtPath string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()
	if projID != "" {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT OR IGNORE INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
			VALUES (?, ?, 'app', ?, ?, 'aqua', ?);`,
			projID, mono, projID, wtPath, now,
		); err != nil {
			t.Fatalf("insert project: %v", err)
		}
	}
	var pPtr *string
	var branch *string
	if projID != "" {
		p := projID
		b := "ace/" + sessID
		pPtr = &p
		branch = &b
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, primary_project_id, title, source, worktree_path, git_branch, engine_id, model_id, behavior_profile_id, attention_state, updated_at)
		VALUES (?, ?, 'test session', 'web', ?, ?, 'eng', 'mdl', 'prof', 'idle', ?);`,
		sessID, pPtr, wtPath, branch, now,
	); err != nil {
		t.Fatalf("insert session %s: %v", sessID, err)
	}
}

type fakeWorkerCtrl struct {
	t          *testing.T
	killCmd    *exec.Cmd
	killedPID  int
	killCalls  atomic.Int32
	replayUpTo atomic.Int32
}

func (f *fakeWorkerCtrl) KillWorker(_ context.Context, _ string) error {
	f.killCalls.Add(1)
	if f.killCmd == nil || f.killCmd.Process == nil {
		return nil
	}
	f.killedPID = f.killCmd.Process.Pid
	if err := syscall.Kill(-f.killedPID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if err := f.killCmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return err
		}
	}
	return nil
}

func (f *fakeWorkerCtrl) ReplaySession(_ context.Context, _ string, uptoTurn int) error {
	f.replayUpTo.Store(int32(uptoTurn))
	return nil
}

type fakeHandoffRunner struct {
	calls atomic.Int32
}

func (f *fakeHandoffRunner) RunStage2Handoff(_ context.Context, sid string) (string, string, error) {
	f.calls.Add(1)
	return sid + "-succ", "Stage 2 structured summary", nil
}

func requireESRCH(t *testing.T, pid int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tk := time.NewTicker(5 * time.Millisecond)
	defer tk.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("pid %d still alive after timeout (last err=%v)", pid, err)
		case <-tk.C:
		}
	}
}

func TestShipCheckpointsConcurrentRepoRefLockGCAnd3ModeRewind(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	store := openTestStore(t, base, clock)

	repoDir := filepath.Join(base, "repo")
	initTestRepo(t, repoDir)
	subRepo := filepath.Join(base, "subrepo")
	initTestRepo(t, subRepo)
	runTestGit(t, repoDir, "submodule", "add", subRepo, "ext/sub")
	runTestGit(t, repoDir, "commit", "-m", "add submodule")

	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-a"
	sessID := "sess-cp"
	seedProjectAndSession(t, store, projID, "PRA", sessID, repoDir)

	// Pre-existing untracked .env must be preserved and never listed in agent_created_untracked_json.
	writeFile(t, filepath.Join(repoDir, ".env"), "SECRET=keep-me\n", 0o600)

	wc := &fakeWorkerCtrl{t: t}
	hr := &fakeHandoffRunner{}
	cm := NewCheckpointManager(store, runtimeDir,
		WithClock(clock),
		WithRetention(20, 7),
		WithWorkerController(wc),
		WithContextHandoffRunner(hr),
	)

	preSnap, err := cm.CapturePreTurn(ctx, &projID, repoDir)
	if err != nil {
		t.Fatalf("CapturePreTurn: %v", err)
	}
	if preSnap.PreTreeSHA == nil || *preSnap.PreTreeSHA == "" {
		t.Fatal("expected non-empty PreTreeSHA")
	}

	// Turn mutations: modify tracked file, create new.txt, and add all skip categories.
	writeFile(t, filepath.Join(repoDir, "app.txt"), "turn 1 edit\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "new.txt"), "agent created\n", 0o644)
	bigData := bytes.Repeat([]byte("A"), int(MaxCheckpointFileBytes)+1)
	if err := os.WriteFile(filepath.Join(repoDir, "large.bin"), bigData, 0o644); err != nil {
		t.Fatalf("write large.bin: %v", err)
	}
	writeFile(t, filepath.Join(repoDir, "node_modules", "pkg", "index.js"), "module.exports={}\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "target", "debug", "app"), "bin", 0o755)
	writeFile(t, filepath.Join(repoDir, "build", "out.o"), "obj", 0o644)
	writeFile(t, filepath.Join(repoDir, ".gradle", "cache"), "cache", 0o644)
	writeFile(t, filepath.Join(repoDir, "app.apk"), "apk", 0o644)
	writeFile(t, filepath.Join(repoDir, "disk.img"), "img", 0o644)
	if err := os.Symlink("/nonexistent/nix-result", filepath.Join(repoDir, "result")); err != nil {
		t.Fatalf("symlink result: %v", err)
	}

	cpInfo, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		UserPromptRaw:    "Apply turn 2 changes",
		PreSnapshot:      &preSnap,
	})
	if err != nil {
		t.Fatalf("CaptureCheckpoint: %v", err)
	}
	if !slices.Equal(cpInfo.AgentCreatedUntracked, []string{"new.txt"}) {
		t.Fatalf("AgentCreatedUntracked = %v, want [new.txt]", cpInfo.AgentCreatedUntracked)
	}
	for _, wantSkip := range []string{"large.bin", "node_modules/", "target/", "build/", ".gradle/", "app.apk", "disk.img", "result", "ext/sub"} {
		found := false
		for _, got := range cpInfo.SkippedPaths {
			if got == wantSkip || strings.TrimSuffix(got, "/") == strings.TrimSuffix(wantSkip, "/") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected skipped path %q in %v", wantSkip, cpInfo.SkippedPaths)
		}
	}
	if slices.Contains(cpInfo.AgentCreatedUntracked, ".env") {
		t.Fatal(".env must never be listed in agent_created_untracked_json")
	}

	// Verify 0 leftover ACE_SHADOW_INDEX-* temp files.
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatalf("readdir runtimeDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ACE_SHADOW_INDEX-") {
			t.Fatalf("leftover shadow index temp file: %s", e.Name())
		}
	}

	// Verify preview makes zero disk modifications.
	prevRes, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		Mode:             RewindPreview,
	})
	if err != nil {
		t.Fatalf("Rewind preview: %v", err)
	}
	if len(prevRes.SkippedPaths) == 0 || prevRes.UserPromptRaw != "Apply turn 2 changes" {
		t.Fatalf("unexpected preview result: %+v", prevRes)
	}
	if got, rerr := os.ReadFile(filepath.Join(repoDir, "app.txt")); rerr != nil || string(got) != "turn 1 edit\n" {
		t.Fatalf("preview mutated app.txt: %q err=%v", string(got), rerr)
	}

	// Verify context_only leaves dirty worktree files 100% untouched.
	ctxRes, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		Mode:             RewindContextOnly,
	})
	if err != nil {
		t.Fatalf("Rewind context_only: %v", err)
	}
	if ctxRes.SuccessorSessionID != sessID+"-succ" || hr.calls.Load() != 1 {
		t.Fatalf("unexpected context_only result: %+v calls=%d", ctxRes, hr.calls.Load())
	}
	if got, rerr := os.ReadFile(filepath.Join(repoDir, "app.txt")); rerr != nil || string(got) != "turn 1 edit\n" {
		t.Fatalf("context_only mutated app.txt: %q err=%v", string(got), rerr)
	}
	if _, serr := os.Stat(filepath.Join(repoDir, "new.txt")); serr != nil {
		t.Fatalf("context_only should keep new.txt: %v", serr)
	}

	// Verify code_only restores tree SHA, deletes new.txt, preserves .env, and records state_delta.
	coRes, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		Mode:             RewindCodeOnly,
	})
	if err != nil {
		t.Fatalf("Rewind code_only: %v", err)
	}
	if !strings.Contains(coRes.StateDelta, "<system-state-delta>") {
		t.Fatalf("expected <system-state-delta> in code_only result, got %q", coRes.StateDelta)
	}
	if got, rerr := os.ReadFile(filepath.Join(repoDir, "app.txt")); rerr != nil || string(got) != "initial line\n" {
		t.Fatalf("code_only did not restore app.txt: %q err=%v", string(got), rerr)
	}
	if _, serr := os.Stat(filepath.Join(repoDir, "new.txt")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("code_only should delete new.txt, stat err=%v", serr)
	}
	if envData, rerr := os.ReadFile(filepath.Join(repoDir, ".env")); rerr != nil || string(envData) != "SECRET=keep-me\n" {
		t.Fatalf("code_only corrupted or deleted .env: %q err=%v", string(envData), rerr)
	}
	var deltaCount int
	if qerr := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta';`, sessID,
	).Scan(&deltaCount); qerr != nil || deltaCount != 1 {
		t.Fatalf("state_delta count=%d err=%v, want 1", deltaCount, qerr)
	}

	// Re-dirty and verify both mode kills active subprocess (ESRCH), replays 1..N-1, returns Turn N raw prompt.
	writeFile(t, filepath.Join(repoDir, "app.txt"), "dirty again\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "new.txt"), "agent again\n", 0o644)
	sleepCmd := exec.Command("sh", "-c", "sleep 60")
	sleepCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("start dummy worker: %v", err)
	}
	wc.killCmd = sleepCmd

	bothRes, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		Mode:             RewindBoth,
	})
	if err != nil {
		t.Fatalf("Rewind both: %v", err)
	}
	requireESRCH(t, wc.killedPID)
	if wc.killCalls.Load() != 1 || wc.replayUpTo.Load() != 1 || bothRes.UserPromptRaw != "Apply turn 2 changes" {
		t.Fatalf("unexpected both rewind result: kills=%d replay=%d prompt=%q", wc.killCalls.Load(), wc.replayUpTo.Load(), bothRes.UserPromptRaw)
	}
	if got, rerr := os.ReadFile(filepath.Join(repoDir, "app.txt")); rerr != nil || string(got) != "initial line\n" {
		t.Fatalf("both did not restore app.txt: %q err=%v", string(got), rerr)
	}
	if _, serr := os.Stat(filepath.Join(repoDir, "new.txt")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("both did not delete new.txt: %v", serr)
	}
	if envData, rerr := os.ReadFile(filepath.Join(repoDir, ".env")); rerr != nil || string(envData) != "SECRET=keep-me\n" {
		t.Fatalf("both corrupted .env: %q err=%v", string(envData), rerr)
	}

	// 10-goroutine ace-refs.lock contention & 20-turn / 7-day ref GC under -race.
	wtRoot := filepath.Join(base, "wt-race")
	wtPaths := make([]string, 10)
	wtSessions := make([]string, 10)
	for i := 0; i < 10; i++ {
		wt := filepath.Join(wtRoot, fmt.Sprintf("wt-%d", i))
		sid := fmt.Sprintf("race-sess-%d", i)
		runTestGit(t, repoDir, "worktree", "add", "-b", "race/"+sid, wt, "HEAD")
		seedProjectAndSession(t, store, projID, "PRA", sid, wt)
		wtPaths[i] = wt
		wtSessions[i] = sid
	}
	startCh := make(chan struct{})
	errCh := make(chan error, 10)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			for turn := 1; turn <= 24; turn++ {
				writeFile(t, filepath.Join(wtPaths[idx], "app.txt"), fmt.Sprintf("wt %d turn %d\n", idx, turn), 0o644)
				if _, cerr := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
					SessionID:        wtSessions[idx],
					PrimaryProjectID: &projID,
					WorktreePath:     wtPaths[idx],
					TurnSeq:          turn,
					UserPromptRaw:    fmt.Sprintf("turn %d", turn),
					RunGC:            turn%5 == 0 || turn == 24,
				}); cerr != nil {
					errCh <- cerr
					return
				}
			}
		}(i)
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	for cerr := range errCh {
		t.Fatalf("concurrent checkpoint/GC failed: %v", cerr)
	}
	for _, sid := range wtSessions {
		refsOut := runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+sid+"/")
		refs := strings.Fields(refsOut)
		if len(refs) != 20 {
			t.Fatalf("session %s has %d refs after 20-turn GC, want 20: %v", sid, len(refs), refs)
		}
		if slices.Contains(refs, CheckpointRefPrefix+sid+"/1") || !slices.Contains(refs, CheckpointRefPrefix+sid+"/24") {
			t.Fatalf("session %s GC kept wrong refs: %v", sid, refs)
		}
	}

	// Verify 7-day age GC prunes refs older than retention window even when count <= 20.
	ageSess := "age-sess"
	seedProjectAndSession(t, store, projID, "PRA", ageSess, repoDir)
	if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID:        ageSess,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          1,
		UserPromptRaw:    "old turn",
	}); err != nil {
		t.Fatalf("age turn 1: %v", err)
	}
	clock.Advance(8 * 24 * time.Hour)
	if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID:        ageSess,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		UserPromptRaw:    "fresh turn",
		RunGC:            true,
	}); err != nil {
		t.Fatalf("age turn 2: %v", err)
	}
	ageRefs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+ageSess+"/"))
	if !slices.Equal(ageRefs, []string{CheckpointRefPrefix + ageSess + "/2"}) {
		t.Fatalf("7-day GC refs = %v, want only turn 2", ageRefs)
	}

	// Verify Projectless non-git parity & NoopShipper even with auto_merge configured globally.
	gnSess := "gn-sess"
	scratchDir := filepath.Join(base, "data", "scratch", gnSess)
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		t.Fatalf("mkdir scratch: %v", err)
	}
	seedProjectAndSession(t, store, "", "", gnSess, scratchDir)
	gnCP, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID:        gnSess,
		PrimaryProjectID: nil,
		WorktreePath:     scratchDir,
		TurnSeq:          1,
		UserPromptRaw:    "general note",
	})
	if err != nil {
		t.Fatalf("Projectless CaptureCheckpoint: %v", err)
	}
	if gnCP.PreTreeSHA != nil || gnCP.PostTreeSHA != nil {
		t.Fatalf("Projectless checkpoint must have nil tree SHAs, got %+v", gnCP)
	}
	shipper, err := NewShipper(config.ShipConfig{Policy: "auto_merge", MergeCommand: []string{"false"}}, nil)
	if err != nil {
		t.Fatalf("NewShipper(nil): %v", err)
	}
	shipRes, err := shipper.Ship(ctx, ShipRequest{SessionID: gnSess, PrimaryProjectID: nil, WorktreePath: scratchDir})
	if err != nil || !shipRes.Noop || shipRes.Policy != "noop" {
		t.Fatalf("expected NoopShipper on Projectless, got res=%+v err=%v", shipRes, err)
	}

	// Sanity check JSON column persisted cleanly.
	var storedSkipped string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT skipped_paths_json FROM checkpoints WHERE session_id = ? AND turn_seq = 2;`, sessID,
	).Scan(&storedSkipped); err != nil {
		t.Fatalf("query skipped_paths_json: %v", err)
	}
	var parsed []string
	if err := json.Unmarshal([]byte(storedSkipped), &parsed); err != nil || len(parsed) == 0 {
		t.Fatalf("invalid stored skipped_paths_json %q err=%v", storedSkipped, err)
	}
}

func TestShipPreparePromotedWorktreeScratchImportAndSymlinkSafety(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo")
	initTestRepo(t, repoDir)
	worktreesRoot := filepath.Join(base, "data", "worktrees")
	scratchDir := filepath.Join(base, "data", "scratch", "sess-promo")

	writeFile(t, filepath.Join(scratchDir, "notes.md"), "hello notes\n", 0o644)
	writeFile(t, filepath.Join(scratchDir, "sub", "spec.txt"), "sub spec payload\n", 0o644)

	secretTarget := filepath.Join(base, "secret-target.txt")
	writeFile(t, secretTarget, "TOP_SECRET_DO_NOT_COPY\n", 0o600)
	if err := os.Symlink("/etc/hosts", filepath.Join(scratchDir, "evil_link")); err != nil {
		t.Fatalf("symlink evil_link: %v", err)
	}
	if err := os.Symlink("/run/secrets/tok", filepath.Join(scratchDir, "dangling_link")); err != nil {
		t.Fatalf("symlink dangling_link: %v", err)
	}
	if err := os.Symlink(secretTarget, filepath.Join(scratchDir, "sub", "local_escape")); err != nil {
		t.Fatalf("symlink local_escape: %v", err)
	}

	res, err := PreparePromotedWorktree(ctx, repoDir, worktreesRoot, "pf", "sess-promo", scratchDir)
	if err != nil {
		t.Fatalf("PreparePromotedWorktree: %v", err)
	}
	if res.Branch != "ace/sess-promo" {
		t.Fatalf("Branch = %q, want ace/sess-promo", res.Branch)
	}
	gotBranch := runTestGit(t, res.WorktreePath, "rev-parse", "--abbrev-ref", "HEAD")
	if gotBranch != "ace/sess-promo" {
		t.Fatalf("git branch = %q, want ace/sess-promo", gotBranch)
	}
	if !slices.Equal(res.ImportedFiles, []string{"notes.md", "sub/spec.txt"}) {
		t.Fatalf("ImportedFiles = %v, want [notes.md sub/spec.txt]", res.ImportedFiles)
	}
	if !slices.Equal(res.SkippedSymlinks, []string{"dangling_link", "evil_link", "sub/local_escape"}) {
		t.Fatalf("SkippedSymlinks = %v, want [dangling_link evil_link sub/local_escape]", res.SkippedSymlinks)
	}

	importRoot := filepath.Join(res.WorktreePath, ScratchImportDirName)
	for rel, want := range map[string]string{
		"notes.md":     "hello notes\n",
		"sub/spec.txt": "sub spec payload\n",
	} {
		data, rerr := os.ReadFile(filepath.Join(importRoot, rel))
		if rerr != nil {
			t.Fatalf("read imported %s: %v", rel, rerr)
		}
		if string(data) != want {
			t.Fatalf("imported %s = %q, want %q", rel, string(data), want)
		}
	}
	for _, bad := range []string{"evil_link", "dangling_link", "sub/local_escape"} {
		if _, lerr := os.Lstat(filepath.Join(importRoot, bad)); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("forbidden symlink %s appeared inside %s: err=%v", bad, ScratchImportDirName, lerr)
		}
	}
}
