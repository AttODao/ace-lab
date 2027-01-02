package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/ship"
)

func seedOfflineGCFixture(t *testing.T) (dataDir, runtimeDir, cfgDir, blobRelPath, orphanWT, repoDir, orphanRef, activeRef, treeRef string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir = filepath.Join(tmp, "data")
	runtimeDir = filepath.Join(tmp, "run")
	cfgDir = filepath.Join(tmp, "cfg")
	repoDir = filepath.Join(tmp, "repo")

	for _, d := range []string{dataDir, runtimeDir, cfgDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Initialize git repository with a linked worktree sharing the same git-common-dir.
	runGit := func(dir string, env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoDir, nil, "init", "-q")
	runGit(repoDir, nil, "config", "user.name", "Test")
	runGit(repoDir, nil, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("gc-lock\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(repoDir, nil, "add", "README.md")
	runGit(repoDir, []string{"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000"}, "commit", "-q", "-m", "init")

	linkedWT := filepath.Join(tmp, "linked-wt")
	runGit(repoDir, nil, "worktree", "add", "-q", "-b", "wt-dedup", linkedWT)

	treeSHA := runGit(repoDir, nil, "rev-parse", "HEAD^{tree}")
	oldCommitTS := time.Now().Add(-30 * 24 * time.Hour).Unix()
	tsStr := strconv.FormatInt(oldCommitTS, 10) + " +0000"
	oldCommit := runGit(repoDir, []string{
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE=" + tsStr, "GIT_COMMITTER_DATE=" + tsStr,
	}, "commit-tree", treeSHA, "-m", "old-cp")

	orphanRef = ship.CheckpointRefPrefix + "sess-gone/1"
	activeRef = ship.CheckpointRefName("sess-live", 1)
	treeRef = ship.CheckpointRefPrefix + "sess-tree/1"
	runGit(repoDir, nil, "update-ref", orphanRef, oldCommit)
	runGit(repoDir, nil, "update-ref", activeRef, oldCommit)
	runGit(repoDir, nil, "update-ref", treeRef, treeSHA)

	// Seed SQLite + CAS blob + orphan managed worktree.
	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	rec, err := bs.PutBytes(ctx, []byte("aged-unreferenced-blob-payload"), "text/plain")
	if err != nil {
		t.Fatalf("bs.PutBytes: %v", err)
	}
	blobRelPath = rec.StorageRelPath

	store, err := db.Open(ctx, coreDBPath(dataDir), bs)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	oldTS := time.Now().Add(-30 * 24 * time.Hour).Unix()
	if err := store.RecordAttachment(ctx, rec, oldTS); err != nil {
		t.Fatalf("RecordAttachment: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO projects(id, monogram, category_glyph, display_name, root_path, accent_token, created_at)
		VALUES ('p1', 'P1', 'app', 'Proj 1', ?, 'aqua', ?);`, repoDir, oldTS); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, title, source, primary_project_id, engine_id, model_id, behavior_profile_id, worktree_path, updated_at)
		VALUES ('sess-live', 'Live', 'chat', 'p1', 'eng', 'm', 'prof', ?, ?);`, linkedWT, oldTS); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:     "sess-live",
		TurnSeq:       1,
		UserPromptRaw: "keep me",
		CreatedAt:     oldTS,
	}); err != nil {
		t.Fatalf("UpsertTurnCheckpoint: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	orphanWT = filepath.Join(dataDir, "worktrees", "p1", "orphan-wt")
	if err := os.MkdirAll(orphanWT, 0o700); err != nil {
		t.Fatalf("mkdir orphanWT: %v", err)
	}
	marker := filepath.Join(orphanWT, "marker.txt")
	if err := os.WriteFile(marker, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("write orphan marker: %v", err)
	}
	thirtyDaysAgo := time.Now().Add(-30 * 24 * time.Hour)
	for _, p := range []string{marker, orphanWT} {
		if err := os.Chtimes(p, thirtyDaysAgo, thirtyDaysAgo); err != nil {
			t.Fatalf("chtimes %s: %v", p, err)
		}
	}

	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(fmt.Sprintf(
		"data_dir = %q\nruntime_dir = %q\n", dataDir, runtimeDir,
	)), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	return dataDir, runtimeDir, cfgDir, blobRelPath, orphanWT, repoDir, orphanRef, activeRef, treeRef
}

func assertNoMutationsAfterBlockedGC(t *testing.T, dataDir, blobRelPath, orphanWT, repoDir, orphanRef string) {
	t.Helper()
	// 1. Blob file untouched.
	bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	if _, err := bs.Get(blobRelPath, blobs.CompressionNone); err != nil {
		t.Fatalf("S9 violation: blob %s mutated/deleted on blocked GC: %v", blobRelPath, err)
	}
	// 2. DB attachments row untouched.
	store, err := db.Open(context.Background(), coreDBPath(dataDir), bs)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	}()
	var count int
	if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM attachments;`).Scan(&count); err != nil {
		t.Fatalf("query attachments count: %v", err)
	}
	if count != 1 {
		t.Fatalf("S9 violation: attachments count = %d, want 1", count)
	}
	// 3. Orphan worktree untouched.
	if _, err := os.Stat(orphanWT); err != nil {
		t.Fatalf("S9 violation: orphan worktree %s mutated/deleted on blocked GC: %v", orphanWT, err)
	}
	// 4. Orphan git checkpoint ref untouched.
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", orphanRef)
	cmd.Dir = repoDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("S9 violation: orphan ref %s mutated/deleted on blocked GC: %v", orphanRef, err)
	}
}

func TestOfflineCtlGCAndDaemonLockExclusion(t *testing.T) {
	t.Setenv("GOCACHE", "off")

	t.Run("offline_ctlGC_fails_closed_when_leader_lock_held_zero_mutations", func(t *testing.T) {
		dataDir, runtimeDir, cfgDir, blobRel, orphanWT, repoDir, orphanRef, _, _ := seedOfflineGCFixture(t)

		leader, err := acp.AcquireLeaderLock(runtimeDir)
		if err != nil {
			t.Fatalf("AcquireLeaderLock: %v", err)
		}
		defer func() {
			if rerr := leader.Release(); rerr != nil {
				t.Errorf("leader.Release: %v", rerr)
			}
		}()

		var out bytes.Buffer
		err = ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir, "--runtime-dir", runtimeDir}, &out)
		if !errors.Is(err, acp.ErrLeaderLockHeld) {
			t.Fatalf("ctlGC err = %v, want ErrLeaderLockHeld", err)
		}
		if !strings.Contains(err.Error(), "ace-ctl gc --addr <addr>") {
			t.Fatalf("ctlGC error %q must point to 'ace-ctl gc --addr <addr>'", err.Error())
		}
		if out.Len() != 0 {
			t.Fatalf("ctlGC stdout on blocked run = %q, want empty", out.String())
		}
		assertNoMutationsAfterBlockedGC(t, dataDir, blobRel, orphanWT, repoDir, orphanRef)
	})

	t.Run("offline_ctlGC_fails_closed_when_gc_lock_held_even_different_runtime_dir", func(t *testing.T) {
		dataDir, _, cfgDir, blobRel, orphanWT, repoDir, orphanRef, _, _ := seedOfflineGCFixture(t)
		otherRuntimeDir := filepath.Join(t.TempDir(), "other-run")

		gcLock, err := procutil.TryAcquireExclusiveFileLock(filepath.Join(dataDir, "gc.lock"))
		if err != nil {
			t.Fatalf("TryAcquireExclusiveFileLock: %v", err)
		}
		defer func() {
			if rerr := gcLock.Release(); rerr != nil {
				t.Errorf("gcLock.Release: %v", rerr)
			}
		}()

		var out bytes.Buffer
		err = ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir, "--runtime-dir", otherRuntimeDir}, &out)
		if !errors.Is(err, procutil.ErrFileLocked) {
			t.Fatalf("ctlGC err = %v, want procutil.ErrFileLocked", err)
		}
		if !strings.Contains(err.Error(), "ace-ctl gc --addr <addr>") {
			t.Fatalf("ctlGC error %q must point to 'ace-ctl gc --addr <addr>'", err.Error())
		}
		if out.Len() != 0 {
			t.Fatalf("ctlGC stdout on blocked run = %q, want empty", out.String())
		}

		// Verify leader.lock on otherRuntimeDir was cleanly released on gc.lock failure.
		leaderCheck, lerr := acp.AcquireLeaderLock(otherRuntimeDir)
		if lerr != nil {
			t.Fatalf("leader.lock leaked after gc.lock failure: %v", lerr)
		}
		if rerr := leaderCheck.Release(); rerr != nil {
			t.Fatalf("leaderCheck.Release: %v", rerr)
		}

		assertNoMutationsAfterBlockedGC(t, dataDir, blobRel, orphanWT, repoDir, orphanRef)
	})

	t.Run("daemon_startup_fails_fast_when_gc_lock_held_and_releases_leader_lock", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "cfg")
		dataDir := filepath.Join(tmp, "data")
		runDir := filepath.Join(tmp, "run")
		for _, d := range []string{cfgDir, dataDir, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(fmt.Sprintf(
			"data_dir = %q\nruntime_dir = %q\n", dataDir, runDir,
		)), 0o600); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}

		gcLock, err := procutil.TryAcquireExclusiveFileLock(filepath.Join(dataDir, "gc.lock"))
		if err != nil {
			t.Fatalf("TryAcquireExclusiveFileLock: %v", err)
		}
		defer func() {
			if rerr := gcLock.Release(); rerr != nil {
				t.Errorf("gcLock.Release: %v", rerr)
			}
		}()

		var out, errBuf bytes.Buffer
		err = cmdDaemon([]string{"--config-dir", cfgDir, "--data-dir", dataDir, "--runtime-dir", runDir}, &out, &errBuf)
		if !errors.Is(err, procutil.ErrFileLocked) {
			t.Fatalf("cmdDaemon err = %v, want procutil.ErrFileLocked", err)
		}
		// S9: core.db must NOT have been created when gc.lock is held.
		if _, serr := os.Stat(coreDBPath(dataDir)); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("S9 violation: core.db stat err = %v, want ErrNotExist", serr)
		}
		// leader.lock must have been cleanly released on fast failure.
		leaderCheck, lerr := acp.AcquireLeaderLock(runDir)
		if lerr != nil {
			t.Fatalf("leader.lock leaked after daemon gc.lock failure: %v", lerr)
		}
		if rerr := leaderCheck.Release(); rerr != nil {
			t.Fatalf("leaderCheck.Release: %v", rerr)
		}
	})

	t.Run("offline_ctlGC_succeeds_when_unlocked_and_sweeps_deduped_orphan_refs", func(t *testing.T) {
		dataDir, runtimeDir, cfgDir, _, _, repoDir, orphanRef, activeRef, treeRef := seedOfflineGCFixture(t)

		var out bytes.Buffer
		if err := ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir, "--runtime-dir", runtimeDir}, &out); err != nil {
			t.Fatalf("ctlGC unlocked failed: %v", err)
		}
		var rep struct {
			BlobsDeleted      int `json:"blobs_deleted"`
			CheckpointsPruned int `json:"checkpoints_pruned"`
			OrphanDirsPruned  int `json:"orphan_dirs_pruned"`
		}
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode ctlGC output: %v (raw=%s)", err, out.String())
		}
		if rep.BlobsDeleted != 1 {
			t.Fatalf("blobs_deleted = %d, want 1", rep.BlobsDeleted)
		}
		if rep.CheckpointsPruned != 1 {
			t.Fatalf("checkpoints_pruned = %d, want 1 (deduplicated across repo + linked worktree)", rep.CheckpointsPruned)
		}
		if rep.OrphanDirsPruned < 1 {
			t.Fatalf("orphan_dirs_pruned = %d, want >= 1", rep.OrphanDirsPruned)
		}

		refExists := func(ref string) bool {
			cmd := exec.Command("git", "show-ref", "--verify", "--quiet", ref)
			cmd.Dir = repoDir
			return cmd.Run() == nil
		}
		if refExists(orphanRef) {
			t.Fatalf("expected orphanRef %s deleted", orphanRef)
		}
		if !refExists(activeRef) {
			t.Fatalf("expected activeRef %s preserved", activeRef)
		}
		if !refExists(treeRef) {
			t.Fatalf("expected non-commit treeRef %s preserved (fail-closed timestamp)", treeRef)
		}
	})
}

func TestOfflineCtlGCRegressionGuards(t *testing.T) {
	t.Setenv("GOCACHE", "off")

	seedAgedOrphanDir := func(t *testing.T, root, sub, name string) (dirPath, markerPath string) {
		t.Helper()
		dirPath = filepath.Join(root, sub, name)
		if err := os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dirPath, err)
		}
		markerPath = filepath.Join(dirPath, "marker.txt")
		if err := os.WriteFile(markerPath, []byte("orphan"), 0o600); err != nil {
			t.Fatalf("write %s: %v", markerPath, err)
		}
		thirtyDaysAgo := time.Now().Add(-30 * 24 * time.Hour)
		for _, p := range []string{markerPath, dirPath} {
			if err := os.Chtimes(p, thirtyDaysAgo, thirtyDaysAgo); err != nil {
				t.Fatalf("chtimes %s: %v", p, err)
			}
		}
		return dirPath, markerPath
	}

	refExists := func(repoDir, ref string) bool {
		cmd := exec.Command("git", "show-ref", "--verify", "--quiet", ref)
		cmd.Dir = repoDir
		return cmd.Run() == nil
	}

	t.Run("runtime_dir_override_prunes_only_locked_runtime_dir", func(t *testing.T) {
		dataDir, cfgRuntimeDir, cfgDir, _, _, _, _, _, _ := seedOfflineGCFixture(t)
		overrideRuntimeDir := filepath.Join(t.TempDir(), "override-run")
		if err := os.MkdirAll(overrideRuntimeDir, 0o700); err != nil {
			t.Fatalf("mkdir overrideRuntimeDir: %v", err)
		}

		// Seed aged orphan subdirs in BOTH dcfg.RuntimeDir and --runtime-dir.
		cfgAddDir, cfgAddMarker := seedAgedOrphanDir(t, cfgRuntimeDir, "add-dirs", "orphan-cfg-add")
		cfgEphDir, cfgEphMarker := seedAgedOrphanDir(t, cfgRuntimeDir, "ephemeral", "orphan-cfg-eph")
		ovAddDir, _ := seedAgedOrphanDir(t, overrideRuntimeDir, "add-dirs", "orphan-ov-add")
		ovEphDir, _ := seedAgedOrphanDir(t, overrideRuntimeDir, "ephemeral", "orphan-ov-eph")

		// Hold leader.lock on dcfg.RuntimeDir to simulate a live daemon there: ctlGC with
		// distinct --runtime-dir must lock and prune ONLY overrideRuntimeDir and leave
		// dcfg.RuntimeDir completely untouched (0 side effects, S9).
		liveLeader, err := acp.AcquireLeaderLock(cfgRuntimeDir)
		if err != nil {
			t.Fatalf("AcquireLeaderLock(cfgRuntimeDir): %v", err)
		}
		defer func() {
			if rerr := liveLeader.Release(); rerr != nil {
				t.Errorf("liveLeader.Release: %v", rerr)
			}
		}()

		var out bytes.Buffer
		if err := ctlGC([]string{
			"--config-dir", cfgDir,
			"--data-dir", dataDir,
			"--runtime-dir", overrideRuntimeDir,
		}, &out); err != nil {
			t.Fatalf("ctlGC with --runtime-dir override failed: %v", err)
		}

		// Locked overrideRuntimeDir orphans MUST be pruned.
		for _, p := range []string{ovAddDir, ovEphDir} {
			if _, serr := os.Stat(p); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("expected locked --runtime-dir orphan %s pruned, stat err = %v", p, serr)
			}
		}
		// S9: Unlocked dcfg.RuntimeDir orphans MUST have 0 mutations.
		for _, p := range []string{cfgAddDir, cfgAddMarker, cfgEphDir, cfgEphMarker} {
			if _, serr := os.Stat(p); serr != nil {
				t.Fatalf("S9 violation: dcfg.RuntimeDir path %s mutated/pruned: %v", p, serr)
			}
		}
	})

	t.Run("data_dir_override_skips_config_projects_orphan_ref_sweep", func(t *testing.T) {
		overrideDataDir, overrideRuntimeDir, _, _, _, overrideRepoDir, overrideOrphanRef, overrideActiveRef, _ := seedOfflineGCFixture(t)

		// Create another daemon's config + git repo containing an aged checkpoint ref
		// that is NOT present in overrideDataDir's DB.
		otherTmp := t.TempDir()
		otherDataDir := filepath.Join(otherTmp, "other-data")
		otherRunDir := filepath.Join(otherTmp, "other-run")
		otherCfgDir := filepath.Join(otherTmp, "other-cfg")
		otherRepoDir := filepath.Join(otherTmp, "other-repo")
		for _, d := range []string{otherDataDir, otherRunDir, otherCfgDir, otherRepoDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", d, err)
			}
		}
		runGit := func(dir string, env []string, args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), env...)
			raw, gerr := cmd.CombinedOutput()
			if gerr != nil {
				t.Fatalf("git %v in %s: %v\n%s", args, dir, gerr, string(raw))
			}
			return strings.TrimSpace(string(raw))
		}
		runGit(otherRepoDir, nil, "init", "-q")
		runGit(otherRepoDir, nil, "config", "user.name", "Test")
		runGit(otherRepoDir, nil, "config", "user.email", "test@example.com")
		if err := os.WriteFile(filepath.Join(otherRepoDir, "README.md"), []byte("other\n"), 0o600); err != nil {
			t.Fatalf("write other README: %v", err)
		}
		runGit(otherRepoDir, nil, "add", "README.md")
		runGit(otherRepoDir, []string{"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000"}, "commit", "-q", "-m", "init")
		treeSHA := runGit(otherRepoDir, nil, "rev-parse", "HEAD^{tree}")
		oldTS := strconv.FormatInt(time.Now().Add(-30*24*time.Hour).Unix(), 10) + " +0000"
		oldCommit := runGit(otherRepoDir, []string{
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_AUTHOR_DATE=" + oldTS, "GIT_COMMITTER_DATE=" + oldTS,
		}, "commit-tree", treeSHA, "-m", "other-active-cp")
		otherRef := ship.CheckpointRefName("sess-other-daemon", 1)
		runGit(otherRepoDir, nil, "update-ref", otherRef, oldCommit)

		cfgTOML := fmt.Sprintf(
			"data_dir = %q\nruntime_dir = %q\n\n[[projects]]\nid = \"other-p\"\nmonogram = \"OP\"\ncategory_glyph = \"app\"\ndisplay_name = \"Other Proj\"\nroot_path = %q\naccent_token = \"aqua\"\n",
			otherDataDir, otherRunDir, otherRepoDir,
		)
		if err := os.WriteFile(filepath.Join(otherCfgDir, "config.toml"), []byte(cfgTOML), 0o600); err != nil {
			t.Fatalf("write other config.toml: %v", err)
		}

		var out bytes.Buffer
		if err := ctlGC([]string{
			"--config-dir", otherCfgDir,
			"--data-dir", overrideDataDir,
			"--runtime-dir", overrideRuntimeDir,
		}, &out); err != nil {
			t.Fatalf("ctlGC with --data-dir override failed: %v", err)
		}

		if refExists(overrideRepoDir, overrideOrphanRef) {
			t.Fatalf("expected overrideRepoDir orphan ref %s pruned", overrideOrphanRef)
		}
		if !refExists(overrideRepoDir, overrideActiveRef) {
			t.Fatalf("expected overrideRepoDir active ref %s preserved", overrideActiveRef)
		}
		// S9: otherRepoDir belongs to otherCfgDir's data_dir, NOT overrideDataDir, so it MUST NOT be swept.
		if !refExists(otherRepoDir, otherRef) {
			t.Fatalf("S9 violation: --data-dir override swept dcfg.Projects repo ref %s", otherRef)
		}
	})

	t.Run("checkpoints_query_error_fails_closed_with_zero_deleted_refs", func(t *testing.T) {
		dataDir, runtimeDir, cfgDir, _, _, repoDir, orphanRef, activeRef, treeRef := seedOfflineGCFixture(t)

		bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		store, err := db.Open(context.Background(), coreDBPath(dataDir), bs)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		// Replace checkpoints with a view that evaluates json('invalid-json') when scanned.
		// Because attachments and events are empty, GCUnreferencedBlobs and RebuildFTS
		// (LEFT JOIN checkpoints) succeed, and ctlGC fails specifically on the checkpoints
		// query/iteration right before sweepOrphanRefs.
		if _, err := store.Writer().ExecContext(context.Background(), `
			DELETE FROM attachments;
			DROP TABLE checkpoints;
			CREATE VIEW checkpoints AS
			SELECT
				'sess-live' AS session_id,
				1 AS turn_seq,
				'' AS changed_files_text,
				NULL AS visual_manifest_sha256,
				'[]' AS evidence_blob_hashes_json
			WHERE json('invalid-json') IS NOT NULL;
		`); err != nil {
			t.Fatalf("install failing checkpoints view: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}

		var out bytes.Buffer
		err = ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir, "--runtime-dir", runtimeDir}, &out)
		if err == nil || (!strings.Contains(err.Error(), "query active checkpoints") && !strings.Contains(err.Error(), "iterate active checkpoints")) {
			t.Fatalf("ctlGC err = %v, want query/iterate active checkpoints error", err)
		}
		if out.Len() != 0 {
			t.Fatalf("ctlGC stdout on checkpoints query error = %q, want empty", out.String())
		}
		// S9: 0 refs deleted when activeRefs could not be read.
		for _, ref := range []string{orphanRef, activeRef, treeRef} {
			if !refExists(repoDir, ref) {
				t.Fatalf("S9 violation: ref %s deleted despite checkpoints query error", ref)
			}
		}
	})

	t.Run("checkpoints_scan_error_fails_closed_with_zero_deleted_refs", func(t *testing.T) {
		dataDir, runtimeDir, cfgDir, _, _, repoDir, orphanRef, activeRef, treeRef := seedOfflineGCFixture(t)

		bs, err := blobs.NewStore(filepath.Join(dataDir, "blobs"))
		if err != nil {
			t.Fatalf("blobs.NewStore: %v", err)
		}
		store, err := db.Open(context.Background(), coreDBPath(dataDir), bs)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		// SQLite dynamic typing permits storing a non-integer string in turn_seq on the
		// real checkpoints table; GCUnreferencedBlobs and RebuildFTS succeed, and ctlGC
		// fails specifically on cpRows.Scan(&sid, &turnSeq).
		if _, err := store.Writer().ExecContext(context.Background(), `
			UPDATE checkpoints SET turn_seq = 'corrupt-non-int' WHERE session_id = 'sess-live' AND turn_seq = 1;
		`); err != nil {
			t.Fatalf("corrupt checkpoints turn_seq: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}

		var out bytes.Buffer
		err = ctlGC([]string{"--config-dir", cfgDir, "--data-dir", dataDir, "--runtime-dir", runtimeDir}, &out)
		if err == nil || !strings.Contains(err.Error(), "scan active checkpoints") {
			t.Fatalf("ctlGC err = %v, want scan active checkpoints error", err)
		}
		if out.Len() != 0 {
			t.Fatalf("ctlGC stdout on checkpoints scan error = %q, want empty", out.String())
		}
		// S9: 0 refs deleted when activeRefs scan failed partway through.
		for _, ref := range []string{orphanRef, activeRef, treeRef} {
			if !refExists(repoDir, ref) {
				t.Fatalf("S9 violation: ref %s deleted despite checkpoints scan error", ref)
			}
		}
	})
}
