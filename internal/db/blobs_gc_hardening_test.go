package db

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/AttODao/ace-lab/internal/blobs"
)

func openBlobGCTestStore(t *testing.T) (*Store, *blobs.Store) {
	t.Helper()
	dir := t.TempDir()
	bs, err := blobs.NewStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := Open(context.Background(), filepath.Join(dir, "core.db"), bs)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("store.Close: %v", cerr)
		}
	})
	return store, bs
}

func TestGCUnreferencedBlobsRecheckBeforeDeleteHardening(t *testing.T) {
	const (
		oldTS    int64 = 1_700_000_000
		graceSec int64 = 3600
		nowUnix  int64 = oldTS + graceSec + 600
	)

	t.Run("preserves_file_when_concurrent_upload_rereferences_between_commit_and_delete", func(t *testing.T) {
		ctx := context.Background()
		store, bs := openBlobGCTestStore(t)

		payload := []byte("concurrent-reupload-payload-same-sha256")
		rec, err := bs.PutBytes(ctx, payload, "text/plain")
		if err != nil {
			t.Fatalf("bs.PutBytes: %v", err)
		}
		if err := store.RecordAttachment(ctx, rec, oldTS); err != nil {
			t.Fatalf("RecordAttachment initial: %v", err)
		}

		// Simulate a concurrent upload re-inserting the same SHA-256 into attachments right
		// after GCUnreferencedBlobs committed its DELETE tx and before s.blobs.Delete runs.
		hookFired := 0
		setGCBeforeUnlinkHook(store, func(hctx context.Context, sha string) {
			hookFired++
			if sha != rec.SHA256 {
				t.Errorf("hook sha = %q, want %q", sha, rec.SHA256)
				return
			}
			if ierr := store.RecordAttachment(hctx, rec, nowUnix); ierr != nil {
				t.Errorf("concurrent RecordAttachment: %v", ierr)
			}
		})
		t.Cleanup(func() { setGCBeforeUnlinkHook(store, nil) })

		deleted, err := store.GCUnreferencedBlobs(ctx, nowUnix, graceSec)
		if err != nil {
			t.Fatalf("GCUnreferencedBlobs: %v", err)
		}
		if hookFired != 1 {
			t.Fatalf("hookFired = %d, want 1", hookFired)
		}
		if deleted != 1 {
			t.Fatalf("deleted attachment rows = %d, want 1", deleted)
		}

		// S9: CAS blob file MUST still exist and decode identically despite the old row GC.
		got, err := bs.Get(rec.StorageRelPath, rec.Compression)
		if err != nil {
			t.Fatalf("expected re-referenced blob preserved on disk, bs.Get err = %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("preserved blob content mismatch: got %q, want %q", string(got), string(payload))
		}
	})

	t.Run("preserves_file_when_event_references_sha_between_commit_and_delete", func(t *testing.T) {
		ctx := context.Background()
		store, bs := openBlobGCTestStore(t)

		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions(id, title, source, engine_id, model_id, behavior_profile_id, worktree_path, updated_at)
			VALUES ('s-gc-recheck', 'GC Recheck', 'chat', 'eng', 'm', 'prof', '', ?);`, oldTS); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		payload := []byte("concurrent-event-ref-payload")
		rec, err := bs.PutBytes(ctx, payload, "text/plain")
		if err != nil {
			t.Fatalf("bs.PutBytes: %v", err)
		}
		if err := store.RecordAttachment(ctx, rec, oldTS); err != nil {
			t.Fatalf("RecordAttachment: %v", err)
		}

		setGCBeforeUnlinkHook(store, func(hctx context.Context, sha string) {
			// Insert an event referencing the blob in payload_json.attachment_hashes
			// (without re-inserting attachments) to verify full live-source re-check.
			pj := `{"attachment_hashes":["` + sha + `"]}`
			if _, eerr := store.InsertEvent(hctx, EventRecord{
				SessionID:   "s-gc-recheck",
				TurnSeq:     1,
				Layer:       1,
				Kind:        "user_message",
				SummaryText: "late ref",
				PayloadJSON: &pj,
				CreatedAt:   nowUnix,
			}); eerr != nil {
				t.Errorf("concurrent InsertEvent: %v", eerr)
			}
		})
		t.Cleanup(func() { setGCBeforeUnlinkHook(store, nil) })

		if _, err := store.GCUnreferencedBlobs(ctx, nowUnix, graceSec); err != nil {
			t.Fatalf("GCUnreferencedBlobs: %v", err)
		}
		got, err := bs.Get(rec.StorageRelPath, rec.Compression)
		if err != nil {
			t.Fatalf("expected event-referenced blob preserved on disk, bs.Get err = %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("preserved blob content mismatch: got %q, want %q", string(got), string(payload))
		}
	})

	t.Run("deletes_genuinely_unreferenced_file_and_fails_closed_on_recheck_error", func(t *testing.T) {
		ctx := context.Background()
		store, bs := openBlobGCTestStore(t)

		// 1. Positive deletion when genuinely unreferenced.
		unrefPayload := []byte("genuinely-unreferenced-blob")
		unrefRec, err := bs.PutBytes(ctx, unrefPayload, "text/plain")
		if err != nil {
			t.Fatalf("bs.PutBytes unref: %v", err)
		}
		if err := store.RecordAttachment(ctx, unrefRec, oldTS); err != nil {
			t.Fatalf("RecordAttachment unref: %v", err)
		}

		deleted, err := store.GCUnreferencedBlobs(ctx, nowUnix, graceSec)
		if err != nil {
			t.Fatalf("GCUnreferencedBlobs unref: %v", err)
		}
		if deleted != 1 {
			t.Fatalf("deleted = %d, want 1", deleted)
		}
		if _, gerr := bs.Get(unrefRec.StorageRelPath, unrefRec.Compression); !errors.Is(gerr, blobs.ErrBlobNotFound) {
			t.Fatalf("expected unreferenced blob deleted, bs.Get err = %v", gerr)
		}

		// 2. Fail-closed on re-check error (canceled context right before re-check):
		//    GCUnreferencedBlobs must return error and preserve the CAS file on disk (S9).
		cancelPayload := []byte("preserve-on-recheck-error")
		cancelRec, err := bs.PutBytes(ctx, cancelPayload, "text/plain")
		if err != nil {
			t.Fatalf("bs.PutBytes cancel: %v", err)
		}
		if err := store.RecordAttachment(ctx, cancelRec, oldTS); err != nil {
			t.Fatalf("RecordAttachment cancel: %v", err)
		}

		gcCtx, cancel := context.WithCancel(ctx)
		setGCBeforeUnlinkHook(store, func(context.Context, string) {
			cancel()
		})
		t.Cleanup(func() { setGCBeforeUnlinkHook(store, nil) })

		_, err = store.GCUnreferencedBlobs(gcCtx, nowUnix, graceSec)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("GCUnreferencedBlobs with canceled recheck err = %v, want context.Canceled", err)
		}
		got, gerr := bs.Get(cancelRec.StorageRelPath, cancelRec.Compression)
		if gerr != nil {
			t.Fatalf("S9 fail-closed violated: blob deleted after recheck error, bs.Get err = %v", gerr)
		}
		if !bytes.Equal(got, cancelPayload) {
			t.Fatalf("preserved blob content mismatch: got %q, want %q", string(got), string(cancelPayload))
		}
	})
}
