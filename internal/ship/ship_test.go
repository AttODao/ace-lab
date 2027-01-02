package ship

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	t           *testing.T
	killCmd     *exec.Cmd
	killedPID   int
	killCalls   atomic.Int32
	replayCalls atomic.Int32
	replayUpTo  atomic.Int32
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
	f.replayCalls.Add(1)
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

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s for sha256: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func requireStateDeltaCount(t *testing.T, store *db.Store, sessID string, want int) {
	t.Helper()
	var got int
	if err := store.Reader().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM events WHERE session_id = ? AND kind = 'state_delta';`, sessID,
	).Scan(&got); err != nil {
		t.Fatalf("query state_delta count: %v", err)
	}
	if got != want {
		t.Fatalf("state_delta count = %d, want %d", got, want)
	}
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

	indexPath := filepath.Join(repoDir, ".git", "index")
	indexSHAInitial := sha256File(t, indexPath)

	preSnap, err := cm.CapturePreTurn(ctx, PreTurnRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
	})
	if err != nil {
		t.Fatalf("CapturePreTurn: %v", err)
	}
	if preSnap.PreTreeSHA == nil || *preSnap.PreTreeSHA == "" {
		t.Fatal("expected non-empty PreTreeSHA")
	}
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHAInitial {
		t.Fatalf(".git/index mutated by CapturePreTurn: got %s want %s", gotIdx, indexSHAInitial)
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
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHAInitial {
		t.Fatalf(".git/index mutated by CaptureCheckpoint: got %s want %s", gotIdx, indexSHAInitial)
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
	if wc.killCalls.Load() != 0 || hr.calls.Load() != 0 {
		t.Fatalf("preview caused side effects: kills=%d handoffs=%d", wc.killCalls.Load(), hr.calls.Load())
	}
	requireStateDeltaCount(t, store, sessID, 0)
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHAInitial {
		t.Fatalf(".git/index mutated by preview: got %s want %s", gotIdx, indexSHAInitial)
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
	if ctxRes.SuccessorSessionID != sessID+"-succ" || hr.calls.Load() != 1 || wc.killCalls.Load() != 0 {
		t.Fatalf("unexpected context_only result: %+v calls=%d kills=%d", ctxRes, hr.calls.Load(), wc.killCalls.Load())
	}
	requireStateDeltaCount(t, store, sessID, 0)
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHAInitial {
		t.Fatalf(".git/index mutated by context_only: got %s want %s", gotIdx, indexSHAInitial)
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
	if wc.killCalls.Load() != 0 || hr.calls.Load() != 1 {
		t.Fatalf("code_only caused unexpected side effects: kills=%d handoffs=%d", wc.killCalls.Load(), hr.calls.Load())
	}
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHAInitial {
		t.Fatalf(".git/index mutated by code_only: got %s want %s", gotIdx, indexSHAInitial)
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
	requireStateDeltaCount(t, store, sessID, 1)

	// Re-dirty and verify both mode kills active subprocess (ESRCH), replays 1..N-1, returns Turn N raw prompt.
	writeFile(t, filepath.Join(repoDir, "app.txt"), "dirty again\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "new.txt"), "agent again\n", 0o644)
	sleepCmd := exec.Command("sh", "-c", "sleep 60")
	sleepCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("start dummy worker: %v", err)
	}
	t.Cleanup(func() {
		if sleepCmd.Process != nil {
			if err := syscall.Kill(-sleepCmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Errorf("cleanup kill dummy worker: %v", err)
			}
			if err := sleepCmd.Wait(); err != nil {
				var exitErr *exec.ExitError
				var errnoErr syscall.Errno
				if !errors.As(err, &exitErr) && !errors.As(err, &errnoErr) && !strings.Contains(err.Error(), "Wait was already called") {
					t.Errorf("cleanup wait dummy worker: %v", err)
				}
			}
		}
	})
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
	if wc.killCalls.Load() != 1 || wc.replayUpTo.Load() != 1 || hr.calls.Load() != 1 || bothRes.UserPromptRaw != "Apply turn 2 changes" {
		t.Fatalf("unexpected both rewind result: kills=%d replay=%d handoffs=%d prompt=%q", wc.killCalls.Load(), wc.replayUpTo.Load(), hr.calls.Load(), bothRes.UserPromptRaw)
	}
	// RewindBoth(turn 2) deletes abandoned turn_seq >= 2 events, including the turn 2 code_only state_delta.
	requireStateDeltaCount(t, store, sessID, 0)
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHAInitial {
		t.Fatalf(".git/index mutated by both: got %s want %s", gotIdx, indexSHAInitial)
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

	// Verify exact 7-day GC boundary: 7*24h - 1s retains turn 1; exact 7*24h prunes turn 1.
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
	clock.Advance(7*24*time.Hour - time.Second)
	if _, err := cm.GCRefs(ctx, repoDir, ageSess); err != nil {
		t.Fatalf("GCRefs at 7d-1s: %v", err)
	}
	keptRefs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+ageSess+"/"))
	if !slices.Equal(keptRefs, []string{CheckpointRefPrefix + ageSess + "/1"}) {
		t.Fatalf("GC at 7d-1s refs = %v, want turn 1 retained", keptRefs)
	}
	clock.Advance(time.Second) // exact 7*24h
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

	// Sanity check JSON column persisted cleanly (note: RewindBoth deleted turn 2 for sessID).
	var remainingCount int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM checkpoints WHERE session_id = ? AND turn_seq = 2;`, sessID,
	).Scan(&remainingCount); err != nil || remainingCount != 0 {
		t.Fatalf("expected turn 2 checkpoint deleted after RewindBoth, got count=%d err=%v", remainingCount, err)
	}
	if refs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+sessID+"/")); len(refs) != 0 {
		t.Fatalf("expected abandoned turn 2 ref deleted after RewindBoth, got %v", refs)
	}

	// Verify sentinel errors via errors.Is.
	if _, err := cm.Rewind(ctx, RewindRequest{SessionID: sessID, TurnSeq: 999, Mode: RewindPreview}); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("expected ErrCheckpointNotFound, got %v", err)
	}
	if _, err := cm.Rewind(ctx, RewindRequest{SessionID: sessID, TurnSeq: 1, Mode: RewindMode("bogus")}); !errors.Is(err, ErrInvalidRewindMode) {
		t.Fatalf("expected ErrInvalidRewindMode, got %v", err)
	}
	if _, err := NewShipper(config.ShipConfig{Policy: "nope"}, &projID); !errors.Is(err, ErrInvalidShipPolicy) {
		t.Fatalf("expected ErrInvalidShipPolicy, got %v", err)
	}
	nonGitDir := filepath.Join(base, "not-a-repo")
	if err := os.MkdirAll(nonGitDir, 0o700); err != nil {
		t.Fatalf("mkdir nonGitDir: %v", err)
	}
	if _, err := cm.GCRefs(ctx, nonGitDir, "s"); !errors.Is(err, ErrGitCommandFailed) {
		t.Fatalf("expected ErrGitCommandFailed, got %v", err)
	}
}

func TestShipMultiTurnPreservesPriorFilesTrackedSkippedAndSymlinkGuard(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	store := openTestStore(t, base, clock)

	repoDir := filepath.Join(base, "mt-repo")
	initTestRepo(t, repoDir)
	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-mt"
	sessID := "sess-mt"
	seedProjectAndSession(t, store, projID, "PMT", sessID, repoDir)

	writeFile(t, filepath.Join(repoDir, ".env"), "SECRET=mt-keep\n", 0o600)
	indexPath := filepath.Join(repoDir, ".git", "index")
	indexSHA := sha256File(t, indexPath)

	wc := &fakeWorkerCtrl{t: t}
	cm := NewCheckpointManager(store, runtimeDir, WithClock(clock), WithWorkerController(wc))

	// Turn 1: create t1.txt, edit app.txt -> v1.
	pre1, err := cm.CapturePreTurn(ctx, PreTurnRequest{SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 1})
	if err != nil {
		t.Fatalf("CapturePreTurn 1: %v", err)
	}
	writeFile(t, filepath.Join(repoDir, "app.txt"), "v1\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "t1.txt"), "turn1-file\n", 0o644)
	cp1, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 1, UserPromptRaw: "turn 1", PreSnapshot: &pre1,
	})
	if err != nil {
		t.Fatalf("CaptureCheckpoint 1: %v", err)
	}
	if !slices.Equal(cp1.AgentCreatedUntracked, []string{"t1.txt"}) {
		t.Fatalf("cp1 agentCreated = %v, want [t1.txt]", cp1.AgentCreatedUntracked)
	}

	// Verify ON CONFLICT updates created_at.
	clock.Advance(42 * time.Second)
	cp1Updated, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 1, UserPromptRaw: "turn 1 updated", PreSnapshot: &pre1,
	})
	if err != nil {
		t.Fatalf("CaptureCheckpoint 1 overwrite: %v", err)
	}
	var gotCreatedAt int64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT created_at FROM checkpoints WHERE session_id = ? AND turn_seq = 1;`, sessID,
	).Scan(&gotCreatedAt); err != nil || gotCreatedAt != cp1Updated.CreatedAt || gotCreatedAt != t0.Unix()+42 {
		t.Fatalf("ON CONFLICT created_at = %d err=%v, want %d", gotCreatedAt, err, t0.Unix()+42)
	}

	// Turn 2: t1.txt must be preserved in PreTreeSHA and PostTreeSHA; create t2.txt, edit app.txt -> v2.
	pre2, err := cm.CapturePreTurn(ctx, PreTurnRequest{SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2})
	if err != nil {
		t.Fatalf("CapturePreTurn 2: %v", err)
	}
	if slices.Contains(pre2.PreUntracked, "t1.txt") {
		t.Fatalf("PreUntracked for turn 2 must exclude prior agent file t1.txt: %v", pre2.PreUntracked)
	}
	if !slices.Contains(pre2.PreUntracked, ".env") {
		t.Fatalf("PreUntracked for turn 2 must retain .env: %v", pre2.PreUntracked)
	}
	writeFile(t, filepath.Join(repoDir, "app.txt"), "v2\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "t2.txt"), "turn2-file\n", 0o644)
	cp2, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2, UserPromptRaw: "turn 2", PreSnapshot: &pre2,
	})
	if err != nil {
		t.Fatalf("CaptureCheckpoint 2: %v", err)
	}
	if !slices.Equal(cp2.AgentCreatedUntracked, []string{"t2.txt"}) {
		t.Fatalf("cp2 agentCreated = %v, want [t2.txt]", cp2.AgentCreatedUntracked)
	}
	if !strings.Contains(runTestGit(t, repoDir, "ls-tree", "-r", "--name-only", *cp2.PreTreeSHA), "t1.txt") {
		t.Fatalf("cp2 PreTreeSHA missing t1.txt")
	}
	if !strings.Contains(runTestGit(t, repoDir, "ls-tree", "-r", "--name-only", *cp2.PostTreeSHA), "t1.txt") {
		t.Fatalf("cp2 PostTreeSHA missing t1.txt")
	}
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHA {
		t.Fatalf(".git/index mutated by multi-turn checkpoints: got %s want %s", gotIdx, indexSHA)
	}

	// Commit tracked skipped files into HEAD (absent from Turn 2 PreTreeSHA) to prove Rewind never deletes them.
	writeFile(t, filepath.Join(repoDir, "build", "tracked.o"), "tracked-obj\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "tracked.apk"), "tracked-apk\n", 0o644)
	runTestGit(t, repoDir, "add", "-f", "build/tracked.o", "tracked.apk")
	runTestGit(t, repoDir, "commit", "-m", "commit tracked skipped artifacts")
	indexSHA = sha256File(t, indexPath)

	// Turn 3: nil PreSnapshot must never claim .env; also introduce a Turn-3-only skipped file.
	writeFile(t, filepath.Join(repoDir, "turn3.img"), "img3\n", 0o644)
	cp3Nil, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 3, UserPromptRaw: "turn 3 nil pre", PreSnapshot: nil,
	})
	if err != nil {
		t.Fatalf("CaptureCheckpoint 3 nil pre: %v", err)
	}
	if len(cp3Nil.AgentCreatedUntracked) != 0 {
		t.Fatalf("nil PreSnapshot must not claim untracked files (including .env), got %v", cp3Nil.AgentCreatedUntracked)
	}
	// Now capture Turn 3 with PreSnapshot creating t3.txt and app.txt -> v3.
	pre3, err := cm.CapturePreTurn(ctx, PreTurnRequest{SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 3})
	if err != nil {
		t.Fatalf("CapturePreTurn 3: %v", err)
	}
	writeFile(t, filepath.Join(repoDir, "app.txt"), "v3\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "t3.txt"), "turn3-file\n", 0o644)
	if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 3, UserPromptRaw: "turn 3", PreSnapshot: &pre3,
	}); err != nil {
		t.Fatalf("CaptureCheckpoint 3: %v", err)
	}

	// Preview of Turn 2 must aggregate skipped paths across turns >= 2 (including turn3.img).
	prev2, err := cm.Rewind(ctx, RewindRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2, Mode: RewindPreview,
	})
	if err != nil {
		t.Fatalf("Rewind preview turn 2: %v", err)
	}
	if !slices.Contains(prev2.SkippedPaths, "turn3.img") {
		t.Fatalf("preview SkippedPaths missing aggregated turn3.img: %v", prev2.SkippedPaths)
	}

	// Rewind(Turn 2, code_only): preserves t1.txt, .env, build/tracked.o, tracked.apk; deletes t2.txt, t3.txt; restores app.txt=v1.
	if _, err := cm.Rewind(ctx, RewindRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2, Mode: RewindCodeOnly,
	}); err != nil {
		t.Fatalf("Rewind code_only turn 2: %v", err)
	}
	if got, rerr := os.ReadFile(filepath.Join(repoDir, "app.txt")); rerr != nil || string(got) != "v1\n" {
		t.Fatalf("app.txt = %q err=%v, want v1", string(got), rerr)
	}
	for _, keep := range []string{"t1.txt", ".env", "build/tracked.o", "tracked.apk", "turn3.img"} {
		if _, serr := os.Stat(filepath.Join(repoDir, keep)); serr != nil {
			t.Fatalf("expected %s preserved after rewind: %v", keep, serr)
		}
	}
	for _, gone := range []string{"t2.txt", "t3.txt"} {
		if _, serr := os.Stat(filepath.Join(repoDir, gone)); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("expected %s deleted after rewind, stat err=%v", gone, serr)
		}
	}
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHA {
		t.Fatalf(".git/index mutated by multi-turn rewind: got %s want %s", gotIdx, indexSHA)
	}

	// RewindBoth(Turn 2) deletes checkpoints & refs for turns >= 2 while retaining turn 1.
	writeFile(t, filepath.Join(repoDir, "t2.txt"), "again\n", 0o644)
	if _, err := cm.Rewind(ctx, RewindRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2, Mode: RewindBoth,
	}); err != nil {
		t.Fatalf("Rewind both turn 2: %v", err)
	}
	refs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+sessID+"/"))
	if !slices.Equal(refs, []string{CheckpointRefPrefix + sessID + "/1"}) {
		t.Fatalf("refs after RewindBoth(2) = %v, want only turn 1", refs)
	}
	var turns []int
	rows, err := store.Reader().QueryContext(ctx, `SELECT turn_seq FROM checkpoints WHERE session_id = ? ORDER BY turn_seq ASC;`, sessID)
	if err != nil {
		t.Fatalf("query remaining checkpoints: %v", err)
	}
	for rows.Next() {
		var ts int
		if serr := rows.Scan(&ts); serr != nil {
			t.Fatalf("scan turn_seq: %v", serr)
		}
		turns = append(turns, ts)
	}
	if cerr := rows.Close(); cerr != nil {
		t.Fatalf("close rows: %v", cerr)
	}
	if !slices.Equal(turns, []int{1}) {
		t.Fatalf("DB checkpoints after RewindBoth(2) = %v, want [1]", turns)
	}

	// Intermediate symlink escape protection in restoreTree.
	outsideDir := filepath.Join(base, "outside-escape")
	outsideVictim := filepath.Join(outsideDir, "victim.txt")
	writeFile(t, outsideVictim, "MUST_SURVIVE\n", 0o600)

	preEsc, err := cm.CapturePreTurn(ctx, PreTurnRequest{SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2})
	if err != nil {
		t.Fatalf("CapturePreTurn esc: %v", err)
	}
	writeFile(t, filepath.Join(repoDir, "esc", "victim.txt"), "agent-nested\n", 0o644)
	if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2, UserPromptRaw: "esc turn", PreSnapshot: &preEsc,
	}); err != nil {
		t.Fatalf("CaptureCheckpoint esc: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(repoDir, "esc")); err != nil {
		t.Fatalf("remove esc dir: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "esc")); err != nil {
		t.Fatalf("symlink esc -> outsideDir: %v", err)
	}
	if _, err := cm.Rewind(ctx, RewindRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 2, Mode: RewindCodeOnly,
	}); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath on intermediate symlink traversal, got %v", err)
	}
	if data, rerr := os.ReadFile(outsideVictim); rerr != nil || string(data) != "MUST_SURVIVE\n" {
		t.Fatalf("outside victim harmed: %q err=%v", string(data), rerr)
	}
}

func TestShipConfiguredPoliciesSelectiveStagingAndHandoff(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	repoDir := filepath.Join(base, "ship-repo")
	initTestRepo(t, repoDir)
	projID := "proj-ship"

	// 1. local_commit stages tracked modification + AgentCreatedUntracked while excluding .env & skipped artifacts.
	writeFile(t, filepath.Join(repoDir, ".env"), "SECRET=never-stage\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "build", "out.o"), "skip-build\n", 0o644)
	bigData := bytes.Repeat([]byte("B"), int(MaxCheckpointFileBytes)+1)
	if err := os.WriteFile(filepath.Join(repoDir, "large.bin"), bigData, 0o644); err != nil {
		t.Fatalf("write large.bin: %v", err)
	}
	writeFile(t, filepath.Join(repoDir, "app.txt"), "shipped edit\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "agent.txt"), "agent file\n", 0o644)

	localShip, err := NewShipper(config.ShipConfig{Policy: "local_commit"}, &projID)
	if err != nil {
		t.Fatalf("NewShipper local_commit: %v", err)
	}
	localRes, err := localShip.Ship(ctx, ShipRequest{
		SessionID:             "s-local",
		PrimaryProjectID:      &projID,
		WorktreePath:          repoDir,
		CommitMessage:         "selective ship",
		AgentCreatedUntracked: []string{"agent.txt", ".env", "build/out.o", "large.bin"},
		PreUntracked:          []string{".env"},
	})
	if err != nil || localRes.CommitSHA == "" || localRes.Policy != "local_commit" {
		t.Fatalf("local_commit failed: res=%+v err=%v", localRes, err)
	}
	committed := runTestGit(t, repoDir, "show", "--pretty=", "--name-only", localRes.CommitSHA)
	if !strings.Contains(committed, "app.txt") || !strings.Contains(committed, "agent.txt") {
		t.Fatalf("commit missing expected files: %q", committed)
	}
	for _, forbidden := range []string{".env", "build/out.o", "large.bin"} {
		if strings.Contains(committed, forbidden) {
			t.Fatalf("commit leaked forbidden file %s: %q", forbidden, committed)
		}
	}

	// 2. pr_review runs PRCommand.
	prShip, err := NewShipper(config.ShipConfig{
		Policy:    "pr_review",
		PRCommand: []string{"sh", "-c", "echo pr-created"},
	}, &projID)
	if err != nil {
		t.Fatalf("NewShipper pr_review: %v", err)
	}
	prRes, err := prShip.Ship(ctx, ShipRequest{SessionID: "s-pr", PrimaryProjectID: &projID, WorktreePath: repoDir})
	if err != nil || prRes.Output != "pr-created" {
		t.Fatalf("pr_review unexpected: res=%+v err=%v", prRes, err)
	}

	// 3. auto_merge runs MergeCommand + PostShipHook in order.
	mergeShip, err := NewShipper(config.ShipConfig{
		Policy:       "auto_merge",
		MergeCommand: []string{"sh", "-c", "echo merged"},
		PostShipHook: []string{"sh", "-c", "echo post-hook"},
	}, &projID)
	if err != nil {
		t.Fatalf("NewShipper auto_merge: %v", err)
	}
	mergeRes, err := mergeShip.Ship(ctx, ShipRequest{SessionID: "s-merge", PrimaryProjectID: &projID, WorktreePath: repoDir})
	if err != nil || mergeRes.Output != "merged\npost-hook" {
		t.Fatalf("auto_merge unexpected: res=%+v err=%v", mergeRes, err)
	}

	// 4. SelfHostHandoffProjects returns HandoffRequired=true with zero hook execution.
	hookMarker := filepath.Join(base, "hook-ran.marker")
	handoffShip, err := NewShipper(config.ShipConfig{
		Policy:                  "auto_merge",
		MergeCommand:            []string{"sh", "-c", "touch " + hookMarker},
		PostShipHook:            []string{"sh", "-c", "touch " + hookMarker},
		SelfHostHandoffProjects: []string{projID},
	}, &projID)
	if err != nil {
		t.Fatalf("NewShipper handoff: %v", err)
	}
	hRes, err := handoffShip.Ship(ctx, ShipRequest{SessionID: "s-ho", PrimaryProjectID: &projID, WorktreePath: repoDir})
	if err != nil || !hRes.HandoffRequired || hRes.Output != "" {
		t.Fatalf("SelfHostHandoff unexpected: res=%+v err=%v", hRes, err)
	}
	if _, serr := os.Stat(hookMarker); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("SelfHostHandoff executed hook despite handoff requirement: err=%v", serr)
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
	outsideDir := filepath.Join(base, "outside-dir")
	writeFile(t, filepath.Join(outsideDir, "leak.txt"), "DIR_LINK_SECRET\n", 0o600)
	if err := os.Symlink("/etc/hosts", filepath.Join(scratchDir, "evil_link")); err != nil {
		t.Fatalf("symlink evil_link: %v", err)
	}
	if err := os.Symlink("/run/secrets/tok", filepath.Join(scratchDir, "dangling_link")); err != nil {
		t.Fatalf("symlink dangling_link: %v", err)
	}
	if err := os.Symlink(secretTarget, filepath.Join(scratchDir, "sub", "local_escape")); err != nil {
		t.Fatalf("symlink local_escape: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(scratchDir, "dir_link")); err != nil {
		t.Fatalf("symlink dir_link: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(scratchDir, "fifo_entry"), 0o600); err != nil {
		t.Fatalf("mkfifo fifo_entry: %v", err)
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
	if !slices.Equal(res.SkippedSymlinks, []string{"dangling_link", "dir_link", "evil_link", "fifo_entry", "sub/local_escape"}) {
		t.Fatalf("SkippedSymlinks = %v, want [dangling_link dir_link evil_link fifo_entry sub/local_escape]", res.SkippedSymlinks)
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
	for _, bad := range []string{"evil_link", "dangling_link", "dir_link", "fifo_entry", "sub/local_escape"} {
		if _, lerr := os.Lstat(filepath.Join(importRoot, bad)); !errors.Is(lerr, os.ErrNotExist) {
			t.Fatalf("forbidden entry %s appeared inside %s: err=%v", bad, ScratchImportDirName, lerr)
		}
	}

	// Pre-existing symlinked .ace-scratch-imported inside repo HEAD must be rejected with ErrUnsafePath.
	symRepo := filepath.Join(base, "sym-repo")
	initTestRepo(t, symRepo)
	if err := os.Symlink(outsideDir, filepath.Join(symRepo, ScratchImportDirName)); err != nil {
		t.Fatalf("symlink import root: %v", err)
	}
	runTestGit(t, symRepo, "add", ScratchImportDirName)
	runTestGit(t, symRepo, "commit", "-m", "commit symlink import root")
	if _, err := PreparePromotedWorktree(ctx, symRepo, worktreesRoot, "pf", "sess-sym-fail", scratchDir); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath when %s is symlink, got %v", ScratchImportDirName, err)
	}

	// Verify legacy PreparePromotedWorktree leaves worktreeinclude slices initialized and empty.
	if len(res.CopiedFiles) != 0 || len(res.SkippedDenied) != 0 || len(res.SkippedOversized) != 0 || len(res.SkippedNonRegular) != 0 || res.WorktreeIncludeBytes != 0 {
		t.Fatalf("legacy PreparePromotedWorktree should not copy worktreeinclude files: %+v", res)
	}
}

func TestShipPromotedWorktreePathCanonicalSanitization(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	repoDir := filepath.Join(base, "repo-path")
	initTestRepo(t, repoDir)
	wtRoot := filepath.Join(base, "data", "worktrees")

	cases := []struct {
		projectID string
		sessionID string
		wantProj  string
		wantSID   string
	}{
		{"pf", "sess-1", "pf", "sess-1"},
		{"proj/a:b", "sess/1?x", "proj_a_b", "sess_1_x"},
		{"..", ".", "default", "default"},
		{"", "ok_id", "default", "ok_id"},
	}
	for _, tc := range cases {
		got := PromotedWorktreePath(wtRoot, tc.projectID, tc.sessionID)
		want := filepath.Join(wtRoot, tc.wantProj, tc.wantSID)
		if got != want {
			t.Fatalf("PromotedWorktreePath(%q, %q) = %q, want %q", tc.projectID, tc.sessionID, got, want)
		}
	}

	// Verify PreparePromotedWorktreeWithOptions creates the exact path returned by PromotedWorktreePath.
	wantWT := PromotedWorktreePath(wtRoot, "proj/x", "sess/y")
	res, err := PreparePromotedWorktreeWithOptions(ctx, repoDir, wtRoot, "proj/x", "sess/y", "", PromoteOptions{})
	if err != nil {
		t.Fatalf("PreparePromotedWorktreeWithOptions: %v", err)
	}
	if res.WorktreePath != wantWT {
		t.Fatalf("WorktreePath = %q, want PromotedWorktreePath %q", res.WorktreePath, wantWT)
	}
	if res.Branch != "ace/sess_y" {
		t.Fatalf("Branch = %q, want ace/sess_y", res.Branch)
	}
}

func TestShipPreparePromotedWorktreeRollbackOnWorktreeIncludeFailure(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()

	repoDir := filepath.Join(base, "repo-rollback")
	initTestRepo(t, repoDir)
	writeFile(t, filepath.Join(repoDir, ".gitignore"), ".env.local\nsecond.env\n", 0o644)
	writeFile(t, filepath.Join(repoDir, ".worktreeinclude"), "*.env*\n", 0o644)
	runTestGit(t, repoDir, "add", ".gitignore", ".worktreeinclude")
	runTestGit(t, repoDir, "commit", "-m", "add worktreeinclude")
	writeFile(t, filepath.Join(repoDir, ".env.local"), "A=1\n", 0o600)
	writeFile(t, filepath.Join(repoDir, "second.env"), "B=2\n", 0o600)

	worktreesRoot := filepath.Join(base, "data", "worktrees")

	assertRolledBack := func(t *testing.T, projectID, sessionID string) {
		t.Helper()
		wtPath := PromotedWorktreePath(worktreesRoot, projectID, sessionID)
		if _, err := os.Lstat(wtPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worktree dir %s leaked after rollback: lstat err=%v", wtPath, err)
		}
		branch := "ace/" + sanitizeRefSegment(sessionID)
		if got := runTestGit(t, repoDir, "branch", "--list", branch); got != "" {
			t.Fatalf("branch %s leaked after rollback: git branch --list=%q", branch, got)
		}
		wtList := runTestGit(t, repoDir, "worktree", "list", "--porcelain")
		if strings.Contains(wtList, wtPath) {
			t.Fatalf("worktree %s still registered in git worktree list:\n%s", wtPath, wtList)
		}
	}

	t.Run("nil_authorizer_rolls_back_worktree_and_branch", func(t *testing.T) {
		_, err := PreparePromotedWorktreeWithOptions(
			ctx, repoDir, worktreesRoot, "proj-rb", "sess-rb-nil", "",
			PromoteOptions{WorktreeInclude: &WorktreeIncludeOptions{Authorizer: nil}},
		)
		if !errors.Is(err, ErrWorktreeIncludeNilAuthorizer) {
			t.Fatalf("err = %v, want ErrWorktreeIncludeNilAuthorizer", err)
		}
		assertRolledBack(t, "proj-rb", "sess-rb-nil")
	})

	t.Run("invalid_extra_pattern_rolls_back_worktree_and_branch", func(t *testing.T) {
		_, err := PreparePromotedWorktreeWithOptions(
			ctx, repoDir, worktreesRoot, "proj-rb", "sess-rb-badpat", "",
			PromoteOptions{WorktreeInclude: &WorktreeIncludeOptions{
				ExtraPatterns: []string{"../escape.env"},
				Authorizer:    func(string) error { return nil },
			}},
		)
		if !errors.Is(err, ErrInvalidWorktreeIncludePattern) {
			t.Fatalf("err = %v, want ErrInvalidWorktreeIncludePattern", err)
		}
		assertRolledBack(t, "proj-rb", "sess-rb-badpat")
	})

	t.Run("canceled_ctx_mid_apply_still_rolls_back_worktree_and_branch", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		_, err := PreparePromotedWorktreeWithOptions(
			cancelCtx, repoDir, worktreesRoot, "proj-rb", "sess-rb-cancel", "",
			PromoteOptions{WorktreeInclude: &WorktreeIncludeOptions{
				Authorizer: func(string) error {
					cancel()
					return nil
				},
			}},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		assertRolledBack(t, "proj-rb", "sess-rb-cancel")
	})
}

func TestShipRewindBothDeletesAbandonedEventsAndCodeOnlyRetainsAll(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	store := openTestStore(t, base, clock)

	repoDir := filepath.Join(base, "ev-repo")
	initTestRepo(t, repoDir)
	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-ev"
	sessID := "sess-ev"
	otherSessID := "sess-ev-other"
	seedProjectAndSession(t, store, projID, "PEV", sessID, repoDir)
	seedProjectAndSession(t, store, projID, "PEV", otherSessID, repoDir)

	wc := &fakeWorkerCtrl{t: t}
	cm := NewCheckpointManager(store, runtimeDir, WithClock(clock), WithWorkerController(wc))

	for turn := 1; turn <= 3; turn++ {
		pre, err := cm.CapturePreTurn(ctx, PreTurnRequest{
			SessionID:        sessID,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			TurnSeq:          turn,
		})
		if err != nil {
			t.Fatalf("CapturePreTurn %d: %v", turn, err)
		}
		writeFile(t, filepath.Join(repoDir, "app.txt"), fmt.Sprintf("turn %d content\n", turn), 0o644)
		if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
			SessionID:        sessID,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			TurnSeq:          turn,
			UserPromptRaw:    fmt.Sprintf("prompt turn %d", turn),
			PreSnapshot:      &pre,
		}); err != nil {
			t.Fatalf("CaptureCheckpoint %d: %v", turn, err)
		}
		clock.Advance(time.Second)
	}

	type eventRow struct {
		turnSeq int
		kind    string
		summary string
	}
	seedEvents := func(sid string, rows []eventRow) {
		t.Helper()
		for _, r := range rows {
			if _, err := store.InsertEvent(ctx, db.EventRecord{
				SessionID:   sid,
				TurnSeq:     r.turnSeq,
				Layer:       1,
				Kind:        r.kind,
				SummaryText: r.summary,
				CreatedAt:   clock.Now().Unix(),
			}); err != nil {
				t.Fatalf("InsertEvent(%s, turn=%d, kind=%s): %v", sid, r.turnSeq, r.kind, err)
			}
			clock.Advance(time.Second)
		}
	}
	queryEvents := func(sid string) []eventRow {
		t.Helper()
		rows, err := store.Reader().QueryContext(ctx,
			`SELECT turn_seq, kind, summary_text FROM events WHERE session_id = ? ORDER BY seq ASC;`,
			sid,
		)
		if err != nil {
			t.Fatalf("query events for %s: %v", sid, err)
		}
		var out []eventRow
		for rows.Next() {
			var er eventRow
			if serr := rows.Scan(&er.turnSeq, &er.kind, &er.summary); serr != nil {
				if cerr := rows.Close(); cerr != nil {
					t.Errorf("close rows after scan error: %v", cerr)
				}
				t.Fatalf("scan event for %s: %v", sid, serr)
			}
			out = append(out, er)
		}
		if rerr := rows.Err(); rerr != nil {
			if cerr := rows.Close(); cerr != nil {
				t.Errorf("close rows after iter error: %v", cerr)
			}
			t.Fatalf("iterate events for %s: %v", sid, rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close event rows for %s: %v", sid, cerr)
		}
		return out
	}

	initialTarget := []eventRow{
		{turnSeq: 0, kind: "state_delta", summary: "session_init_token"},
		{turnSeq: 1, kind: "user_message", summary: "turn1_user_retained"},
		{turnSeq: 1, kind: "assistant_message", summary: "turn1_assistant_retained"},
		{turnSeq: 2, kind: "user_message", summary: "turn2_user_abandoned"},
		{turnSeq: 2, kind: "assistant_message", summary: "turn2_assistant_abandoned"},
		{turnSeq: 3, kind: "user_message", summary: "turn3_user_abandoned"},
		{turnSeq: 3, kind: "assistant_message", summary: "turn3_assistant_abandoned"},
	}
	initialOther := []eventRow{
		{turnSeq: 1, kind: "user_message", summary: "other_turn1_untouched"},
		{turnSeq: 2, kind: "user_message", summary: "other_turn2_untouched"},
		{turnSeq: 3, kind: "user_message", summary: "other_turn3_untouched"},
	}
	seedEvents(sessID, initialTarget)
	seedEvents(otherSessID, initialOther)

	// RewindCodeOnly(turnSeq=2) must retain all existing events across turns 0..3 and append its state_delta.
	if _, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		Mode:             RewindCodeOnly,
	}); err != nil {
		t.Fatalf("RewindCodeOnly(2): %v", err)
	}
	wantAfterCodeOnly := append(slices.Clone(initialTarget), eventRow{
		turnSeq: 2,
		kind:    "state_delta",
		summary: "code_only rewind to turn 2",
	})
	if got := queryEvents(sessID); !slices.Equal(got, wantAfterCodeOnly) {
		t.Fatalf("events after RewindCodeOnly(2) = %+v, want %+v", got, wantAfterCodeOnly)
	}
	if wc.killCalls.Load() != 0 {
		t.Fatalf("RewindCodeOnly killed worker %d times, want 0", wc.killCalls.Load())
	}

	// RewindBoth(turnSeq=2) must atomically delete checkpoints and events with turn_seq >= 2
	// while retaining turn_seq < 2 and leaving other sessions untouched.
	if _, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          2,
		Mode:             RewindBoth,
	}); err != nil {
		t.Fatalf("RewindBoth(2): %v", err)
	}
	if wc.killCalls.Load() != 1 || wc.replayUpTo.Load() != 1 {
		t.Fatalf("RewindBoth(2) worker state: kills=%d replayUpTo=%d, want 1 and 1", wc.killCalls.Load(), wc.replayUpTo.Load())
	}
	wantAfterBoth := initialTarget[:3]
	if got := queryEvents(sessID); !slices.Equal(got, wantAfterBoth) {
		t.Fatalf("events after RewindBoth(2) = %+v, want %+v", got, wantAfterBoth)
	}
	if gotOther := queryEvents(otherSessID); !slices.Equal(gotOther, initialOther) {
		t.Fatalf("other session events mutated by RewindBoth(2) = %+v, want %+v", gotOther, initialOther)
	}

	// Verify FTS5 index cleaned up abandoned turn >= 2 events via events_ad trigger while retaining turn < 2.
	for _, abandonedTerm := range []string{"turn2_user_abandoned", "turn3_assistant_abandoned"} {
		hits, err := store.SearchEvents(ctx, "PEV", abandonedTerm)
		if err != nil {
			t.Fatalf("SearchEvents(%q): %v", abandonedTerm, err)
		}
		if len(hits) != 0 {
			t.Fatalf("FTS5 returned %d hits for abandoned term %q, want 0", len(hits), abandonedTerm)
		}
	}
	retainedHits, err := store.SearchEvents(ctx, "PEV", "turn1_user_retained")
	if err != nil {
		t.Fatalf("SearchEvents(turn1_user_retained): %v", err)
	}
	if len(retainedHits) != 1 || retainedHits[0].SessionID != sessID || retainedHits[0].TurnSeq != 1 {
		t.Fatalf("FTS5 retained hits = %+v, want 1 hit for %s turn 1", retainedHits, sessID)
	}

	// Verify checkpoints with turn_seq >= 2 were deleted in the same transaction.
	var remainingCPTurns []int
	cpRows, err := store.Reader().QueryContext(ctx,
		`SELECT turn_seq FROM checkpoints WHERE session_id = ? ORDER BY turn_seq ASC;`,
		sessID,
	)
	if err != nil {
		t.Fatalf("query checkpoints: %v", err)
	}
	for cpRows.Next() {
		var ts int
		if serr := cpRows.Scan(&ts); serr != nil {
			if cerr := cpRows.Close(); cerr != nil {
				t.Errorf("close cpRows after scan error: %v", cerr)
			}
			t.Fatalf("scan checkpoint turn_seq: %v", serr)
		}
		remainingCPTurns = append(remainingCPTurns, ts)
	}
	if rerr := cpRows.Err(); rerr != nil {
		if cerr := cpRows.Close(); cerr != nil {
			t.Errorf("close cpRows after iter error: %v", cerr)
		}
		t.Fatalf("iterate cpRows: %v", rerr)
	}
	if cerr := cpRows.Close(); cerr != nil {
		t.Fatalf("close cpRows: %v", cerr)
	}
	if !slices.Equal(remainingCPTurns, []int{1}) {
		t.Fatalf("remaining checkpoints after RewindBoth(2) = %v, want [1]", remainingCPTurns)
	}

	// Rejection path: nonexistent turn returns ErrCheckpointNotFound with zero additional side effects.
	if _, err := cm.Rewind(ctx, RewindRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          99,
		Mode:             RewindBoth,
	}); !errors.Is(err, ErrCheckpointNotFound) {
		t.Fatalf("RewindBoth(99) err = %v, want ErrCheckpointNotFound", err)
	}
	if wc.killCalls.Load() != 1 {
		t.Fatalf("RewindBoth(99) caused worker kill side effect: kills=%d, want 1", wc.killCalls.Load())
	}
	if got := queryEvents(sessID); !slices.Equal(got, wantAfterBoth) {
		t.Fatalf("events changed after rejected RewindBoth(99): %+v, want %+v", got, wantAfterBoth)
	}
}

func TestCheckpointManagerDeleteSessionRefs(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC))
	store := openTestStore(t, base, clock)

	repoDir := filepath.Join(base, "del-refs-repo")
	initTestRepo(t, repoDir)
	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-del"
	// Include colons (sanitized to "_") and a shared prefix to prove trailing-slash isolation.
	sess1 := "flow:run-del:s1"
	sess2 := "flow:run-del:s1-keep"
	seedProjectAndSession(t, store, projID, "PDL", sess1, repoDir)
	seedProjectAndSession(t, store, projID, "PDL", sess2, repoDir)

	cm := NewCheckpointManager(store, runtimeDir, WithClock(clock))
	for turn := 1; turn <= 3; turn++ {
		writeFile(t, filepath.Join(repoDir, "app.txt"), fmt.Sprintf("s1 turn %d\n", turn), 0o644)
		if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
			SessionID:        sess1,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			TurnSeq:          turn,
			UserPromptRaw:    fmt.Sprintf("s1 turn %d", turn),
		}); err != nil {
			t.Fatalf("CaptureCheckpoint(%s, %d): %v", sess1, turn, err)
		}
		clock.Advance(time.Second)
	}
	for turn := 1; turn <= 2; turn++ {
		writeFile(t, filepath.Join(repoDir, "app.txt"), fmt.Sprintf("s2 turn %d\n", turn), 0o644)
		if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
			SessionID:        sess2,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			TurnSeq:          turn,
			UserPromptRaw:    fmt.Sprintf("s2 turn %d", turn),
		}); err != nil {
			t.Fatalf("CaptureCheckpoint(%s, %d): %v", sess2, turn, err)
		}
		clock.Advance(time.Second)
	}

	safe1 := sanitizeRefSegment(sess1)
	safe2 := sanitizeRefSegment(sess2)
	wantDeleted1 := []string{
		CheckpointRefPrefix + safe1 + "/1",
		CheckpointRefPrefix + safe1 + "/2",
		CheckpointRefPrefix + safe1 + "/3",
	}
	wantKept2 := []string{
		CheckpointRefPrefix + safe2 + "/1",
		CheckpointRefPrefix + safe2 + "/2",
	}
	sess2SHAs := make(map[string]string, len(wantKept2))
	for _, ref := range wantKept2 {
		sess2SHAs[ref] = runTestGit(t, repoDir, "rev-parse", ref)
	}
	indexPath := filepath.Join(repoDir, ".git", "index")
	indexSHA := sha256File(t, indexPath)

	deleted, err := cm.DeleteSessionRefs(ctx, repoDir, sess1)
	if err != nil {
		t.Fatalf("DeleteSessionRefs(%s): %v", sess1, err)
	}
	if !slices.Equal(deleted, wantDeleted1) {
		t.Fatalf("DeleteSessionRefs(%s) = %v, want %v", sess1, deleted, wantDeleted1)
	}
	if got1 := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+safe1+"/")); len(got1) != 0 {
		t.Fatalf("expected all %s refs deleted, remaining = %v", sess1, got1)
	}
	got2 := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+safe2+"/"))
	if !slices.Equal(got2, wantKept2) {
		t.Fatalf("%s refs after deleting %s = %v, want %v", sess2, sess1, got2, wantKept2)
	}
	for _, ref := range wantKept2 {
		if gotSHA := runTestGit(t, repoDir, "rev-parse", ref); gotSHA != sess2SHAs[ref] {
			t.Fatalf("ref %s SHA changed: got %s want %s", ref, gotSHA, sess2SHAs[ref])
		}
	}
	if gotIdx := sha256File(t, indexPath); gotIdx != indexSHA {
		t.Fatalf(".git/index mutated by DeleteSessionRefs: got %s want %s", gotIdx, indexSHA)
	}

	// Idempotency: deleting already-cleaned session returns nil, nil and leaves sess2 intact.
	deletedAgain, err := cm.DeleteSessionRefs(ctx, repoDir, sess1)
	if err != nil || deletedAgain != nil {
		t.Fatalf("second DeleteSessionRefs(%s) = (%v, %v), want (nil, nil)", sess1, deletedAgain, err)
	}

	// Linked git worktree path also resolves git common dir and deletes only target session refs.
	wtDir := filepath.Join(base, "del-wt")
	runTestGit(t, repoDir, "worktree", "add", "-b", "ace/wt-del", wtDir, "HEAD")
	sessWT := "sess-wt-del"
	seedProjectAndSession(t, store, projID, "PDL", sessWT, wtDir)
	writeFile(t, filepath.Join(wtDir, "app.txt"), "wt turn 1\n", 0o644)
	if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID:        sessWT,
		PrimaryProjectID: &projID,
		WorktreePath:     wtDir,
		TurnSeq:          1,
		UserPromptRaw:    "wt turn 1",
	}); err != nil {
		t.Fatalf("CaptureCheckpoint(%s): %v", sessWT, err)
	}
	wtDeleted, err := cm.DeleteSessionRefs(ctx, wtDir, sessWT)
	if err != nil || !slices.Equal(wtDeleted, []string{CheckpointRefPrefix + sessWT + "/1"}) {
		t.Fatalf("DeleteSessionRefs(wtDir, %s) = (%v, %v), want [%s/1], nil", sessWT, wtDeleted, err, CheckpointRefPrefix+sessWT)
	}

	// Missing, non-git, non-directory, and empty inputs return nil, nil cleanly.
	nonGitDir := filepath.Join(base, "plain-dir")
	if err := os.MkdirAll(nonGitDir, 0o700); err != nil {
		t.Fatalf("mkdir nonGitDir: %v", err)
	}
	plainFile := filepath.Join(base, "plain.txt")
	writeFile(t, plainFile, "not a dir\n", 0o600)
	for _, tc := range []struct {
		name string
		path string
		sid  string
	}{
		{name: "missing_path", path: filepath.Join(base, "does-not-exist"), sid: sess2},
		{name: "non_git_dir", path: nonGitDir, sid: sess2},
		{name: "regular_file", path: plainFile, sid: sess2},
		{name: "empty_path", path: "   ", sid: sess2},
		{name: "empty_session", path: repoDir, sid: "   "},
	} {
		got, derr := cm.DeleteSessionRefs(ctx, tc.path, tc.sid)
		if derr != nil || got != nil {
			t.Fatalf("DeleteSessionRefs(%s) = (%v, %v), want (nil, nil)", tc.name, got, derr)
		}
	}

	// Canceled context fails closed with context.Canceled and leaves sess2 refs untouched.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if got, cerr := cm.DeleteSessionRefs(canceledCtx, repoDir, sess2); !errors.Is(cerr, context.Canceled) || got != nil {
		t.Fatalf("DeleteSessionRefs(canceled) = (%v, %v), want (nil, context.Canceled)", got, cerr)
	}
	got2After := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+safe2+"/"))
	if !slices.Equal(got2After, wantKept2) {
		t.Fatalf("%s refs altered after edge-case/canceled calls: %v, want %v", sess2, got2After, wantKept2)
	}
}

func TestShipRewindRejectsGitlessCheckpointRowAndGuardsAutonomousDecisionsFK(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	store := openTestStore(t, base, clock)

	const decisionsJSON = `[{"topic":"rewind-safety","decision":"keep-db-intact","rationale":"no git snapshot","impact":"low"}]`

	// Missing session must fail with db.ErrSessionNotFound and insert 0 checkpoint rows.
	if err := store.UpsertCheckpointAutonomousDecisions(ctx, "missing-session-fk", 1, "orphan prompt", decisionsJSON, clock.Now().Unix()); !errors.Is(err, db.ErrSessionNotFound) {
		t.Fatalf("UpsertCheckpointAutonomousDecisions(missing session) err = %v, want db.ErrSessionNotFound", err)
	}
	var orphanCount int
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM checkpoints WHERE session_id = ?;`, "missing-session-fk",
	).Scan(&orphanCount); err != nil || orphanCount != 0 {
		t.Fatalf("orphan checkpoint rows = %d err=%v, want 0", orphanCount, err)
	}

	repoDir := filepath.Join(base, "gitless-cp-repo")
	initTestRepo(t, repoDir)
	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-gitless"
	sessID := "sess-gitless"
	seedProjectAndSession(t, store, projID, "PGL", sessID, repoDir)

	wc := &fakeWorkerCtrl{t: t}
	hr := &fakeHandoffRunner{}
	cm := NewCheckpointManager(store, runtimeDir, WithClock(clock), WithWorkerController(wc), WithContextHandoffRunner(hr))

	// Capture a valid Turn 1 git checkpoint so the session has an existing checkpoint ref and DB row.
	pre1, err := cm.CapturePreTurn(ctx, PreTurnRequest{SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 1})
	if err != nil {
		t.Fatalf("CapturePreTurn 1: %v", err)
	}
	writeFile(t, filepath.Join(repoDir, "app.txt"), "turn 1 edit\n", 0o644)
	if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: 1, UserPromptRaw: "turn 1 prompt", PreSnapshot: &pre1,
	}); err != nil {
		t.Fatalf("CaptureCheckpoint 1: %v", err)
	}
	clock.Advance(time.Second)

	// Dirty worktree on Turn 2 and create a Turn 2 checkpoints row with NULL pre_tree_sha via UpsertCheckpointAutonomousDecisions.
	writeFile(t, filepath.Join(repoDir, "app.txt"), "turn 2 dirty edit\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "dirty-untracked.txt"), "keep untouched\n", 0o644)
	indexPath := filepath.Join(repoDir, ".git", "index")
	indexSHA := sha256File(t, indexPath)

	if err := store.UpsertCheckpointAutonomousDecisions(ctx, sessID, 2, "turn 2 autonomous prompt", decisionsJSON, clock.Now().Unix()); err != nil {
		t.Fatalf("UpsertCheckpointAutonomousDecisions(turn 2): %v", err)
	}
	clock.Advance(time.Second)

	// Also insert a Turn 3 checkpoints row with whitespace-only pre_tree_sha to verify TrimSpace guard.
	blankSHA := "   "
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID: sessID, TurnSeq: 3, UserPromptRaw: "turn 3 blank sha", PreTreeSHA: &blankSHA, CreatedAt: clock.Now().Unix(),
	}); err != nil {
		t.Fatalf("UpsertTurnCheckpoint(turn 3 blank sha): %v", err)
	}
	clock.Advance(time.Second)

	type eventRow struct {
		turnSeq int
		kind    string
		summary string
	}
	type checkpointRow struct {
		turnSeq       int
		preTreeIsNull bool
		preTreeSHA    string
		decisionsJSON string
	}

	initialEvents := []eventRow{
		{turnSeq: 1, kind: "user_message", summary: "turn 1 user"},
		{turnSeq: 1, kind: "assistant_message", summary: "turn 1 assistant"},
		{turnSeq: 2, kind: "user_message", summary: "turn 2 user"},
		{turnSeq: 2, kind: "assistant_message", summary: "turn 2 assistant"},
		{turnSeq: 3, kind: "user_message", summary: "turn 3 user"},
	}
	for _, ev := range initialEvents {
		if _, err := store.InsertEvent(ctx, db.EventRecord{
			SessionID: sessID, TurnSeq: ev.turnSeq, Layer: 1, Kind: ev.kind, SummaryText: ev.summary, CreatedAt: clock.Now().Unix(),
		}); err != nil {
			t.Fatalf("InsertEvent(turn=%d, kind=%s): %v", ev.turnSeq, ev.kind, err)
		}
		clock.Advance(time.Second)
	}

	queryEvents := func() []eventRow {
		t.Helper()
		rows, qerr := store.Reader().QueryContext(ctx,
			`SELECT turn_seq, kind, summary_text FROM events WHERE session_id = ? ORDER BY seq ASC;`, sessID)
		if qerr != nil {
			t.Fatalf("query events: %v", qerr)
		}
		var out []eventRow
		for rows.Next() {
			var r eventRow
			if serr := rows.Scan(&r.turnSeq, &r.kind, &r.summary); serr != nil {
				t.Fatalf("scan event row: %v (close=%v)", serr, rows.Close())
			}
			out = append(out, r)
		}
		if rerr := rows.Err(); rerr != nil {
			t.Fatalf("iterate event rows: %v (close=%v)", rerr, rows.Close())
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close event rows: %v", cerr)
		}
		return out
	}

	queryCheckpoints := func() []checkpointRow {
		t.Helper()
		rows, qerr := store.Reader().QueryContext(ctx,
			`SELECT turn_seq, pre_tree_sha IS NULL, COALESCE(pre_tree_sha, ''), autonomous_decisions_json
			 FROM checkpoints WHERE session_id = ? ORDER BY turn_seq ASC;`, sessID)
		if qerr != nil {
			t.Fatalf("query checkpoints: %v", qerr)
		}
		var out []checkpointRow
		for rows.Next() {
			var r checkpointRow
			if serr := rows.Scan(&r.turnSeq, &r.preTreeIsNull, &r.preTreeSHA, &r.decisionsJSON); serr != nil {
				t.Fatalf("scan checkpoint row: %v (close=%v)", serr, rows.Close())
			}
			out = append(out, r)
		}
		if rerr := rows.Err(); rerr != nil {
			t.Fatalf("iterate checkpoint rows: %v (close=%v)", rerr, rows.Close())
		}
		if cerr := rows.Close(); cerr != nil {
			t.Fatalf("close checkpoint rows: %v", cerr)
		}
		return out
	}

	wantCheckpoints := queryCheckpoints()
	if len(wantCheckpoints) != 3 || !wantCheckpoints[1].preTreeIsNull || wantCheckpoints[1].decisionsJSON != decisionsJSON || wantCheckpoints[2].preTreeSHA != blankSHA {
		t.Fatalf("unexpected initial checkpoints: %+v", wantCheckpoints)
	}
	wantRefs := []string{CheckpointRefPrefix + sessID + "/1"}
	if gotRefs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+sessID+"/")); !slices.Equal(gotRefs, wantRefs) {
		t.Fatalf("initial refs = %v, want %v", gotRefs, wantRefs)
	}

	cases := []struct {
		name    string
		turnSeq int
		mode    RewindMode
	}{
		{name: "null_pre_tree_sha_code_only", turnSeq: 2, mode: RewindCodeOnly},
		{name: "null_pre_tree_sha_both", turnSeq: 2, mode: RewindBoth},
		{name: "blank_pre_tree_sha_code_only", turnSeq: 3, mode: RewindCodeOnly},
		{name: "blank_pre_tree_sha_both", turnSeq: 3, mode: RewindBoth},
	}

	for _, tc := range cases {
		res, rerr := cm.Rewind(ctx, RewindRequest{
			SessionID: sessID, PrimaryProjectID: &projID, WorktreePath: repoDir, TurnSeq: tc.turnSeq, Mode: tc.mode,
		})
		if !errors.Is(rerr, ErrCheckpointNotFound) {
			t.Fatalf("%s: Rewind err = %v, want ErrCheckpointNotFound", tc.name, rerr)
		}
		if res.StateDelta != "" || res.RestoredTreeSHA != "" || len(res.DeletedFiles) != 0 {
			t.Fatalf("%s: expected empty RewindResult on error, got %+v", tc.name, res)
		}
		if wc.killCalls.Load() != 0 || wc.replayCalls.Load() != 0 || hr.calls.Load() != 0 {
			t.Fatalf("%s: side effects kills=%d replays=%d handoffs=%d, want 0", tc.name, wc.killCalls.Load(), wc.replayCalls.Load(), hr.calls.Load())
		}
		requireStateDeltaCount(t, store, sessID, 0)
		if gotEvents := queryEvents(); !slices.Equal(gotEvents, initialEvents) {
			t.Fatalf("%s: events mutated = %+v, want %+v", tc.name, gotEvents, initialEvents)
		}
		if gotCPs := queryCheckpoints(); !slices.Equal(gotCPs, wantCheckpoints) {
			t.Fatalf("%s: checkpoints mutated = %+v, want %+v", tc.name, gotCPs, wantCheckpoints)
		}
		if gotApp, ferr := os.ReadFile(filepath.Join(repoDir, "app.txt")); ferr != nil || string(gotApp) != "turn 2 dirty edit\n" {
			t.Fatalf("%s: app.txt mutated = %q err=%v", tc.name, string(gotApp), ferr)
		}
		if gotUntracked, ferr := os.ReadFile(filepath.Join(repoDir, "dirty-untracked.txt")); ferr != nil || string(gotUntracked) != "keep untouched\n" {
			t.Fatalf("%s: dirty-untracked.txt mutated = %q err=%v", tc.name, string(gotUntracked), ferr)
		}
		if gotIdx := sha256File(t, indexPath); gotIdx != indexSHA {
			t.Fatalf("%s: .git/index mutated = %s, want %s", tc.name, gotIdx, indexSHA)
		}
		if gotRefs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+sessID+"/")); !slices.Equal(gotRefs, wantRefs) {
			t.Fatalf("%s: checkpoint refs mutated = %v, want %v", tc.name, gotRefs, wantRefs)
		}
	}
}

const deltaNewPkgGoSrc = `package newpkg

type Widget struct {
	Name string
}

func (w *Widget) Label() string {
	return w.Name
}

func Build() int {
	return 1
}
`

const deltaCalcGoSrc = `package pkg

type Calc struct {
	Base int
}

type Small interface {
	Get() int
}

func NewCalc(base int) *Calc {
	return &Calc{Base: base}
}

func (c *Calc) Get() int {
	return c.Base
}

func (c *Calc) Add(n int) int {
	return c.Base + n
}

func (c *Calc) Reset() {
	c.Base = 0
}
`

func TestCaptureWorktreeDeltaSnapshotTrackedUntrackedDeletionsAndFingerprint(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	repoDir := filepath.Join(base, "delta-repo")
	initTestRepo(t, repoDir)

	writeFile(t, filepath.Join(repoDir, "remove_me.txt"), "one\ntwo\n", 0o644)
	runTestGit(t, repoDir, "add", "remove_me.txt")
	runTestGit(t, repoDir, "commit", "-m", "add removable")
	headSHA := runTestGit(t, repoDir, "rev-parse", "HEAD")

	// Tracked edit: 1 line -> 3 lines, so 2 added lines.
	writeFile(t, filepath.Join(repoDir, "app.txt"), "initial line\nsecond line\nthird line\n", 0o644)
	// Tracked deletion: 2 removed lines.
	if err := os.Remove(filepath.Join(repoDir, "remove_me.txt")); err != nil {
		t.Fatalf("remove remove_me.txt: %v", err)
	}
	// New untracked Go file: exactly 13 lines.
	writeFile(t, filepath.Join(repoDir, "internal", "newpkg", "new.go"), deltaNewPkgGoSrc, 0o644)
	// Untracked artifact under a skipped directory must never be reported.
	writeFile(t, filepath.Join(repoDir, "node_modules", "dep", "index.js"), "module.exports = 1;\n", 0o644)

	snap, err := CaptureWorktreeDeltaSnapshot(ctx, repoDir, headSHA)
	if err != nil {
		t.Fatalf("CaptureWorktreeDeltaSnapshot: %v", err)
	}
	if snap.WorktreePath != repoDir {
		t.Fatalf("WorktreePath = %q, want %q", snap.WorktreePath, repoDir)
	}
	if snap.HeadSHA != headSHA {
		t.Fatalf("HeadSHA = %q, want %q", snap.HeadSHA, headSHA)
	}
	if snap.PreTreeSHA != headSHA {
		t.Fatalf("PreTreeSHA = %q, want %q", snap.PreTreeSHA, headSHA)
	}
	if snap.PostTreeSHA != "" {
		t.Fatalf("PostTreeSHA = %q, want empty", snap.PostTreeSHA)
	}
	wantPaths := []string{"app.txt", "internal/newpkg/new.go", "remove_me.txt"}
	if !slices.Equal(snap.ChangedPaths, wantPaths) {
		t.Fatalf("ChangedPaths = %v, want %v", snap.ChangedPaths, wantPaths)
	}
	if snap.DiffAddedLines != 15 || snap.DiffDeletedLines != 2 || snap.DiffTotalLines != 17 {
		t.Fatalf("diff lines = (+%d, -%d, total %d), want (+15, -2, total 17)",
			snap.DiffAddedLines, snap.DiffDeletedLines, snap.DiffTotalLines)
	}
	if len(snap.WorkspaceFingerprint) != 64 {
		t.Fatalf("WorkspaceFingerprint length = %d, want 64", len(snap.WorkspaceFingerprint))
	}
	if _, derr := hex.DecodeString(snap.WorkspaceFingerprint); derr != nil {
		t.Fatalf("WorkspaceFingerprint is not hex: %v", derr)
	}

	// The fingerprint is deterministic when the worktree is unchanged.
	stable, err := CaptureWorktreeDeltaSnapshot(ctx, repoDir, headSHA)
	if err != nil {
		t.Fatalf("CaptureWorktreeDeltaSnapshot(stable): %v", err)
	}
	if stable.WorkspaceFingerprint != snap.WorkspaceFingerprint {
		t.Fatalf("fingerprint drifted without edits: %q vs %q", stable.WorkspaceFingerprint, snap.WorkspaceFingerprint)
	}
	if !slices.Equal(stable.ChangedPaths, wantPaths) {
		t.Fatalf("stable ChangedPaths = %v, want %v", stable.ChangedPaths, wantPaths)
	}

	// Mutating a changed file must change the fingerprint.
	writeFile(t, filepath.Join(repoDir, "internal", "newpkg", "new.go"), deltaNewPkgGoSrc+"\nfunc Extra() {}\n", 0o644)
	drifted, err := CaptureWorktreeDeltaSnapshot(ctx, repoDir, headSHA)
	if err != nil {
		t.Fatalf("CaptureWorktreeDeltaSnapshot(drifted): %v", err)
	}
	if drifted.WorkspaceFingerprint == snap.WorkspaceFingerprint {
		t.Fatalf("fingerprint unchanged after mutating a changed file: %q", drifted.WorkspaceFingerprint)
	}
	if !slices.Equal(drifted.ChangedPaths, wantPaths) {
		t.Fatalf("drifted ChangedPaths = %v, want %v", drifted.ChangedPaths, wantPaths)
	}

	// CloneChangedPaths is a defensive copy; the snapshot stays immutable.
	clone := snap.CloneChangedPaths()
	clone[0] = "mutated"
	if snap.ChangedPaths[0] != "app.txt" {
		t.Fatalf("snapshot ChangedPaths mutated through clone: %v", snap.ChangedPaths)
	}
}

func TestWorktreeDeltaSnapshotSymbolsForGoFileCacheAndTraversalGuard(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	repoDir := filepath.Join(base, "symbols-repo")
	initTestRepo(t, repoDir)
	calcPath := filepath.Join(repoDir, "pkg", "calc.go")
	writeFile(t, calcPath, deltaCalcGoSrc, 0o644)

	snap, err := CaptureWorktreeDeltaSnapshot(ctx, repoDir, "")
	if err != nil {
		t.Fatalf("CaptureWorktreeDeltaSnapshot: %v", err)
	}
	want := []GoSymbolRange{
		{Name: "Calc", Kind: "type", StartLine: 3, EndLine: 5},
		{Name: "Small", Kind: "type", StartLine: 7, EndLine: 9},
		{Name: "NewCalc", Kind: "func", StartLine: 11, EndLine: 13},
		{Name: "Calc.Get", Kind: "method", StartLine: 15, EndLine: 17},
		{Name: "Calc.Add", Kind: "method", StartLine: 19, EndLine: 21},
		{Name: "Calc.Reset", Kind: "method", StartLine: 23, EndLine: 25},
	}
	got, err := snap.SymbolsForGoFile("pkg/calc.go")
	if err != nil {
		t.Fatalf("SymbolsForGoFile(pkg/calc.go): %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SymbolsForGoFile = %+v, want %+v", got, want)
	}

	// Returned ranges are defensive copies.
	got[0].Name = "Mutated"
	again, err := snap.SymbolsForGoFile("pkg/calc.go")
	if err != nil {
		t.Fatalf("SymbolsForGoFile(second): %v", err)
	}
	if !slices.Equal(again, want) {
		t.Fatalf("SymbolsForGoFile(second) = %+v, want %+v", again, want)
	}

	// Cached: replacing the file with unparseable Go must not trigger a re-parse.
	writeFile(t, calcPath, "package pkg\nfunc Broken(\n", 0o644)
	cached, err := snap.SymbolsForGoFile("pkg/calc.go")
	if err != nil {
		t.Fatalf("cached SymbolsForGoFile: %v", err)
	}
	if !slices.Equal(cached, want) {
		t.Fatalf("cached SymbolsForGoFile = %+v, want %+v", cached, want)
	}

	// A cold snapshot must surface the parse failure instead of returning stale symbols.
	fresh, err := CaptureWorktreeDeltaSnapshot(ctx, repoDir, "")
	if err != nil {
		t.Fatalf("CaptureWorktreeDeltaSnapshot(fresh): %v", err)
	}
	if _, perr := fresh.SymbolsForGoFile("pkg/calc.go"); perr == nil {
		t.Fatal("SymbolsForGoFile(broken Go source) = nil error, want parse failure")
	}

	for _, bad := range []string{"../escape.go", "pkg/../../escape.go", "/etc/passwd.go", ""} {
		if _, berr := snap.SymbolsForGoFile(bad); !errors.Is(berr, ErrUnsafePath) {
			t.Fatalf("SymbolsForGoFile(%q) error = %v, want ErrUnsafePath", bad, berr)
		}
	}
	if _, nerr := snap.SymbolsForGoFile("app.txt"); nerr == nil {
		t.Fatal("SymbolsForGoFile(app.txt) = nil error, want non-Go rejection")
	}
	if _, merr := snap.SymbolsForGoFile("pkg/missing.go"); !errors.Is(merr, os.ErrNotExist) {
		t.Fatalf("SymbolsForGoFile(pkg/missing.go) error = %v, want os.ErrNotExist", merr)
	}
	outside := filepath.Join(base, "outside.go")
	writeFile(t, outside, "package outside\n", 0o644)
	if serr := os.Symlink(outside, filepath.Join(repoDir, "pkg", "escape.go")); serr != nil {
		t.Fatalf("symlink escape.go: %v", serr)
	}
	if _, eerr := snap.SymbolsForGoFile("pkg/escape.go"); !errors.Is(eerr, ErrUnsafePath) {
		t.Fatalf("SymbolsForGoFile(pkg/escape.go) error = %v, want ErrUnsafePath", eerr)
	}
}

func TestCaptureWorktreeDeltaSnapshotUnbornRepoAndCheckpointWiring(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	clock := config.NewFakeClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
	store := openTestStore(t, base, clock)

	unborn := filepath.Join(base, "unborn-repo")
	if err := os.MkdirAll(unborn, 0o755); err != nil {
		t.Fatalf("mkdir unborn repo: %v", err)
	}
	runTestGit(t, unborn, "init", "-b", "main")
	writeFile(t, filepath.Join(unborn, "new.txt"), "alpha\nbeta\n", 0o644)

	unbornSnap, err := CaptureWorktreeDeltaSnapshot(ctx, unborn, "")
	if err != nil {
		t.Fatalf("CaptureWorktreeDeltaSnapshot(unborn): %v", err)
	}
	if unbornSnap.HeadSHA != "" {
		t.Fatalf("unborn HeadSHA = %q, want empty", unbornSnap.HeadSHA)
	}
	if unbornSnap.PreTreeSHA != EmptyTreeSHA {
		t.Fatalf("unborn PreTreeSHA = %q, want %q", unbornSnap.PreTreeSHA, EmptyTreeSHA)
	}
	if !slices.Equal(unbornSnap.ChangedPaths, []string{"new.txt"}) {
		t.Fatalf("unborn ChangedPaths = %v, want [new.txt]", unbornSnap.ChangedPaths)
	}
	if unbornSnap.DiffAddedLines != 2 || unbornSnap.DiffDeletedLines != 0 || unbornSnap.DiffTotalLines != 2 {
		t.Fatalf("unborn diff lines = (+%d, -%d, total %d), want (+2, -0, total 2)",
			unbornSnap.DiffAddedLines, unbornSnap.DiffDeletedLines, unbornSnap.DiffTotalLines)
	}

	repoDir := filepath.Join(base, "wired-repo")
	initTestRepo(t, repoDir)
	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-delta"
	sessID := "sess-delta"
	seedProjectAndSession(t, store, projID, "DLT", sessID, repoDir)
	cm := NewCheckpointManager(store, runtimeDir, WithClock(clock))

	pre, err := cm.CapturePreTurn(ctx, PreTurnRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          1,
	})
	if err != nil {
		t.Fatalf("CapturePreTurn: %v", err)
	}
	if pre.PreTreeSHA == nil {
		t.Fatal("CapturePreTurn PreTreeSHA = nil, want tree SHA")
	}
	writeFile(t, filepath.Join(repoDir, "app.txt"), "initial line\nchanged line\n", 0o644)
	writeFile(t, filepath.Join(repoDir, "extra.go"), "package extra\n", 0o644)

	info, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
		SessionID:        sessID,
		PrimaryProjectID: &projID,
		WorktreePath:     repoDir,
		TurnSeq:          1,
		UserPromptRaw:    "turn 1",
		PreSnapshot:      &pre,
	})
	if err != nil {
		t.Fatalf("CaptureCheckpoint: %v", err)
	}
	if info.Delta == nil {
		t.Fatal("CaptureCheckpoint Delta = nil, want populated snapshot")
	}
	if info.Delta.PreTreeSHA != *pre.PreTreeSHA {
		t.Fatalf("Delta.PreTreeSHA = %q, want %q", info.Delta.PreTreeSHA, *pre.PreTreeSHA)
	}
	if info.Delta.HeadSHA == "" {
		t.Fatal("Delta.HeadSHA = empty, want HEAD commit SHA")
	}
	if info.PostTreeSHA == nil || info.Delta.PostTreeSHA != *info.PostTreeSHA {
		t.Fatalf("Delta.PostTreeSHA = %q, want %v", info.Delta.PostTreeSHA, info.PostTreeSHA)
	}
	wantPaths := []string{"app.txt", "extra.go"}
	if !slices.Equal(info.Delta.ChangedPaths, wantPaths) {
		t.Fatalf("Delta.ChangedPaths = %v, want %v", info.Delta.ChangedPaths, wantPaths)
	}
	if info.Delta.DiffAddedLines != 2 || info.Delta.DiffDeletedLines != 0 || info.Delta.DiffTotalLines != 2 {
		t.Fatalf("Delta diff lines = (+%d, -%d, total %d), want (+2, -0, total 2)",
			info.Delta.DiffAddedLines, info.Delta.DiffDeletedLines, info.Delta.DiffTotalLines)
	}
	if len(info.Delta.WorkspaceFingerprint) != 64 {
		t.Fatalf("Delta.WorkspaceFingerprint length = %d, want 64", len(info.Delta.WorkspaceFingerprint))
	}
}

func TestCheckpointGCRefsWithRetention(t *testing.T) {
	base := isolateEnv(t)
	ctx := context.Background()
	t0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	clock := config.NewFakeClock(t0)
	store := openTestStore(t, base, clock)

	repoDir := filepath.Join(base, "gc-ret-repo")
	initTestRepo(t, repoDir)
	runtimeDir := filepath.Join(base, "run", "ace-lab")
	projID := "proj-gcret"
	sessID := "sess-gcret"
	seedProjectAndSession(t, store, projID, "GCR", sessID, repoDir)

	// Default retention is 7 days (168h).
	cm := NewCheckpointManager(store, runtimeDir, WithClock(clock), WithRetention(50, 7))

	capture := func(turn int, content string) {
		t.Helper()
		pre, err := cm.CapturePreTurn(ctx, PreTurnRequest{
			SessionID:        sessID,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			TurnSeq:          turn,
		})
		if err != nil {
			t.Fatalf("CapturePreTurn %d: %v", turn, err)
		}
		writeFile(t, filepath.Join(repoDir, "app.txt"), content, 0o644)
		if _, err := cm.CaptureCheckpoint(ctx, CaptureCheckpointRequest{
			SessionID:        sessID,
			PrimaryProjectID: &projID,
			WorktreePath:     repoDir,
			TurnSeq:          turn,
			UserPromptRaw:    fmt.Sprintf("turn %d", turn),
			PreSnapshot:      &pre,
		}); err != nil {
			t.Fatalf("CaptureCheckpoint %d: %v", turn, err)
		}
	}

	// Turn 1 at t0, Turn 2 at t0+36h, now at t0+50h.
	capture(1, "v1\n")
	clock.Advance(36 * time.Hour)
	capture(2, "v2\n")
	clock.Advance(14 * time.Hour) // turn 1 age=50h, turn 2 age=14h

	// Baseline retention (7 days) prunes nothing when override <= 0.
	if pruned, err := cm.GCRefsWithRetention(ctx, repoDir, sessID, 0); err != nil || len(pruned) != 0 {
		t.Fatalf("GCRefsWithRetention(0) = (%v, %v), want (empty, nil)", pruned, err)
	}

	// Override retention to 24h prunes turn 1 (50h old) and retains turn 2 (14h old).
	if pruned, err := cm.GCRefsWithRetention(ctx, repoDir, sessID, 24*3600); err != nil || !slices.Equal(pruned, []string{CheckpointRefPrefix + sessID + "/1"}) {
		t.Fatalf("GCRefsWithRetention(24h) = (%v, %v), want ([%s1], nil)", pruned, err, CheckpointRefPrefix+sessID+"/")
	}
	gotRefs := strings.Fields(runTestGit(t, repoDir, "for-each-ref", "--format=%(refname)", CheckpointRefPrefix+sessID+"/"))
	wantRefs := []string{CheckpointRefPrefix + sessID + "/2"}
	if !slices.Equal(gotRefs, wantRefs) {
		t.Fatalf("remaining checkpoint refs = %v, want %v", gotRefs, wantRefs)
	}
}

// TestShipCommandTimeoutZeroDisablesCapAndPositiveEnforces pins ship.command_timeout_s:
// 0 imposes no per-command wall-clock cap (parent ctx cancellation still applies) while a
// positive value bounds the post-commit policy command and fails it on timeout.
func TestShipCommandTimeoutZeroDisablesCapAndPositiveEnforces(t *testing.T) {
	ctx := context.Background()
	base := isolateEnv(t)
	workDir := filepath.Join(base, "ship-timeout-dir")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	projID := "proj-ship-command-timeout"

	newShipper := func(t *testing.T, cfg config.ShipConfig) *ConfiguredShipper {
		t.Helper()
		s, err := NewShipper(cfg, &projID)
		if err != nil {
			t.Fatalf("NewShipper: %v", err)
		}
		cs, ok := s.(*ConfiguredShipper)
		if !ok {
			t.Fatalf("NewShipper type = %T, want *ConfiguredShipper", s)
		}
		return cs
	}

	// 1. CommandTimeoutS == 0 imposes no timeout: a command longer than the 1s positive
	// boundary below still completes with its full output.
	t.Run("zero_timeout_runs_past_one_second", func(t *testing.T) {
		s := newShipper(t, config.ShipConfig{
			Policy:          "pr_review",
			PRCommand:       []string{"sh", "-c", "sleep 1.2; printf zero-timeout-ok"},
			CommandTimeoutS: 0,
		})
		start := time.Now()
		out, err := s.runPostCommitPolicyCommands(ctx, workDir)
		if err != nil {
			t.Fatalf("runPostCommitPolicyCommands(CommandTimeoutS=0) err = %v, want nil (no wall-clock cap)", err)
		}
		if strings.TrimSpace(out) != "zero-timeout-ok" {
			t.Fatalf("output = %q, want zero-timeout-ok", out)
		}
		if elapsed := time.Since(start); elapsed < time.Second {
			t.Fatalf("elapsed = %s, want >= 1s for the 1.2s command (test assumption broken)", elapsed)
		}
	})

	// 2. CommandTimeoutS == 0 still propagates parent ctx cancellation.
	t.Run("zero_timeout_still_honors_parent_ctx", func(t *testing.T) {
		s := newShipper(t, config.ShipConfig{
			Policy:          "pr_review",
			PRCommand:       []string{"sh", "-c", "exec sleep 30"},
			CommandTimeoutS: 0,
		})
		cctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := s.runPostCommitPolicyCommands(cctx, workDir)
		if err == nil {
			t.Fatal("runPostCommitPolicyCommands err = nil, want parent ctx deadline error")
		}
		if !strings.Contains(err.Error(), "ship: pr_command failed") {
			t.Fatalf("err = %v, want ship: pr_command failed wrapper", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("elapsed = %s, want parent ctx cancellation well before the 30s command", elapsed)
		}
	})

	// 3. Positive CommandTimeoutS bounds every post-commit command slot.
	for _, tc := range []struct {
		name       string
		cfg        config.ShipConfig
		wantPrefix string
	}{
		{
			name: "positive_timeout_pr_command",
			cfg: config.ShipConfig{
				Policy:          "pr_review",
				PRCommand:       []string{"sh", "-c", "exec sleep 30"},
				CommandTimeoutS: 1,
			},
			wantPrefix: "ship: pr_command failed",
		},
		{
			name: "positive_timeout_merge_command",
			cfg: config.ShipConfig{
				Policy:          "auto_merge",
				MergeCommand:    []string{"sh", "-c", "exec sleep 30"},
				CommandTimeoutS: 1,
			},
			wantPrefix: "ship: merge_command failed",
		},
		{
			name: "positive_timeout_post_ship_hook",
			cfg: config.ShipConfig{
				Policy:          "auto_merge",
				PostShipHook:    []string{"sh", "-c", "exec sleep 30"},
				CommandTimeoutS: 1,
			},
			wantPrefix: "ship: post_ship_hook failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newShipper(t, tc.cfg)
			start := time.Now()
			_, err := s.runPostCommitPolicyCommands(ctx, workDir)
			if err == nil {
				t.Fatal("runPostCommitPolicyCommands err = nil, want configured timeout failure")
			}
			if !strings.Contains(err.Error(), tc.wantPrefix) {
				t.Fatalf("err = %v, want %q wrapper", err, tc.wantPrefix)
			}
			elapsed := time.Since(start)
			if elapsed < 900*time.Millisecond || elapsed > 6*time.Second {
				t.Fatalf("elapsed = %s, want ~1s configured timeout", elapsed)
			}
		})
	}

	// 4. Boundary: a fast command still passes under a positive timeout.
	t.Run("positive_timeout_fast_command_passes", func(t *testing.T) {
		s := newShipper(t, config.ShipConfig{
			Policy:          "pr_review",
			PRCommand:       []string{"printf", "fast-ok"},
			CommandTimeoutS: 1,
		})
		out, err := s.runPostCommitPolicyCommands(ctx, workDir)
		if err != nil || strings.TrimSpace(out) != "fast-ok" {
			t.Fatalf("runPostCommitPolicyCommands = (%q, %v), want (fast-ok, nil)", out, err)
		}
	})
}
