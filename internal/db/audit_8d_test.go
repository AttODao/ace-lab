package db_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/db"
)

func TestPutAndRecordBlobNilSentinelAndUpsertTurnCheckpoint(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "core.db"), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	if _, err := store.PutAndRecordBlob(ctx, []byte("hello"), "text/plain"); !errors.Is(err, db.ErrNilBlobStore) {
		t.Fatalf("PutAndRecordBlob with nil blobs = %v, want ErrNilBlobStore", err)
	}

	if err := store.InsertSession(ctx, db.SessionRecord{
		ID:                "sess-cp",
		Title:             "Checkpoint Test",
		Source:            "web",
		TaskKind:          "code",
		Mode:              "act",
		WorktreePath:      tmp,
		RoleID:            "implementer",
		EngineID:          "eng-1",
		ModelID:           "model-1",
		BehaviorProfileID: "prof-1",
		AttentionState:    "idle",
		UpdatedAt:         1000,
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}

	// Invalid JSON rejected.
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:                 "sess-cp",
		TurnSeq:                   1,
		AgentCreatedUntrackedJSON: "{not-json",
		CreatedAt:                 1000,
	}); err == nil || !strings.Contains(err.Error(), "agent_created_untracked_json") {
		t.Fatalf("expected invalid agent_created_untracked_json error, got %v", err)
	}
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:        "sess-cp",
		TurnSeq:          1,
		SkippedPathsJSON: "[unclosed",
		CreatedAt:        1000,
	}); err == nil || !strings.Contains(err.Error(), "skipped_paths_json") {
		t.Fatalf("expected invalid skipped_paths_json error, got %v", err)
	}

	// Insert with visual manifest + evidence hashes (record attachment row for FK).
	manifestHex := strings.Repeat("a", 64)
	evHex := strings.Repeat("b", 64)
	if err := store.RecordAttachment(ctx, blobs.Record{
		SHA256:         manifestHex,
		MIMEType:       "application/json",
		ByteSize:       2,
		Compression:    "none",
		StorageRelPath: "aa/" + manifestHex,
	}, 1000); err != nil {
		t.Fatalf("RecordAttachment: %v", err)
	}
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:                 "sess-cp",
		TurnSeq:                   1,
		UserPromptRaw:             "first",
		AgentCreatedUntrackedJSON: `["new.go"]`,
		SkippedPathsJSON:          `["ignored.bin"]`,
		ChangedFilesText:          "new.go",
		VerificationStatus:        "passed",
		VisualManifestSHA256:      &manifestHex,
		EvidenceBlobHashes:        []string{"cas:sha256:" + evHex},
		CreatedAt:                 1001,
	}); err != nil {
		t.Fatalf("UpsertTurnCheckpoint initial: %v", err)
	}

	// Subsequent upsert omitting visual evidence must preserve existing values.
	if err := store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:        "sess-cp",
		TurnSeq:          1,
		UserPromptRaw:    "updated",
		ChangedFilesText: "new.go main.go",
		CreatedAt:        1002,
	}); err != nil {
		t.Fatalf("UpsertTurnCheckpoint update: %v", err)
	}

	var gotManifest sql.NullString
	var gotEvidence string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT visual_manifest_sha256, evidence_blob_hashes_json FROM checkpoints WHERE session_id = ? AND turn_seq = 1;`,
		"sess-cp",
	).Scan(&gotManifest, &gotEvidence); err != nil {
		t.Fatalf("query checkpoint: %v", err)
	}
	if !gotManifest.Valid || gotManifest.String != manifestHex {
		t.Fatalf("visual_manifest_sha256 = %+v, want %q", gotManifest, manifestHex)
	}
	if gotEvidence != `["`+evHex+`"]` {
		t.Fatalf("evidence_blob_hashes_json = %q, want %q", gotEvidence, `["`+evHex+`"]`)
	}
}
