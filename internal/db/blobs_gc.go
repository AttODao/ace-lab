package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
)

var (
	gcBeforeUnlinkMu    sync.RWMutex
	gcBeforeUnlinkHooks map[*Store]func(ctx context.Context, sha string)
)

func setGCBeforeUnlinkHook(s *Store, fn func(ctx context.Context, sha string)) {
	gcBeforeUnlinkMu.Lock()
	defer gcBeforeUnlinkMu.Unlock()
	if fn == nil {
		delete(gcBeforeUnlinkHooks, s)
		return
	}
	if gcBeforeUnlinkHooks == nil {
		gcBeforeUnlinkHooks = make(map[*Store]func(ctx context.Context, sha string))
	}
	gcBeforeUnlinkHooks[s] = fn
}

func (s *Store) invokeGCBeforeUnlinkHook(ctx context.Context, sha string) {
	gcBeforeUnlinkMu.RLock()
	fn := gcBeforeUnlinkHooks[s]
	gcBeforeUnlinkMu.RUnlock()
	if fn != nil {
		fn(ctx, sha)
	}
}

// Blob reference owner kinds stored in blob_refs.owner_kind. They mirror the SQLite trigger
// definitions in schemaV12BlobRefsDeleteTriggersSQL and friends, so owner ids must stay
// byte-identical to the trigger expressions.
const (
	BlobRefOwnerEvent             = "event"
	BlobRefOwnerCheckpoint        = "checkpoint"
	BlobRefOwnerFlowNode          = "flow_node"
	BlobRefOwnerPromptQueue       = "prompt_queue"
	BlobRefOwnerSwarmEntry        = "swarm_entry"
	BlobRefOwnerSwarmMember       = "swarm_member"
	BlobRefOwnerPromptDraft       = "prompt_draft"
	BlobRefOwnerHandoffCard       = "handoff_card"
	BlobRefOwnerKnowledgeProposal = "knowledge_proposal"
)

// eventBlobRefOwnerID renders the blob_refs.owner_id of an events row.
func eventBlobRefOwnerID(seq int64) string { return strconv.FormatInt(seq, 10) }

// checkpointBlobRefOwnerID renders the blob_refs.owner_id of a checkpoints row.
func checkpointBlobRefOwnerID(sessionID string, turnSeq int) string {
	return sessionID + "#" + strconv.Itoa(turnSeq)
}

// flowNodeBlobRefOwnerID renders the blob_refs.owner_id of a flow_nodes row.
func flowNodeBlobRefOwnerID(runID, nodeID string) string { return runID + "#" + nodeID }

// swarmMemberBlobRefOwnerID renders the blob_refs.owner_id of a swarm_members row.
func swarmMemberBlobRefOwnerID(runID, memberID string) string { return runID + "#" + memberID }

// ExtractNormalizedSHA256Refs scans inputs for bare 64-hex digests plus "sha256:<hex>" and
// "cas:sha256:<hex>" references and returns normalized bare lowercase digests in first-seen
// order. It works on arbitrary scalar columns, JSON arrays, and free-form text columns, which
// is what the blob_refs ledger backfill and per-write synchronization require.
func ExtractNormalizedSHA256Refs(inputs ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, input := range inputs {
		if input == "" {
			continue
		}
		runStart := -1
		for i := 0; i <= len(input); i++ {
			isHex := false
			if i < len(input) {
				c := input[i]
				isHex = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			}
			if isHex {
				if runStart < 0 {
					runStart = i
				}
				continue
			}
			if runStart >= 0 {
				if i-runStart == 64 {
					norm, err := blobs.NormalizeSHA256Hex(strings.ToLower(input[runStart:i]))
					if err == nil && !seen[norm] {
						seen[norm] = true
						out = append(out, norm)
					}
				}
				runStart = -1
			}
		}
	}
	return out
}

// SyncBlobRefsTx replaces every blob_refs row owned by (ownerKind, ownerID) with the normalized
// digests extracted from rawRefs that exist in attachments. It is idempotent and safe to call
// alongside the schema triggers, which maintain the same rows for table-local blob columns.
func SyncBlobRefsTx(ctx context.Context, tx *sql.Tx, ownerKind, ownerID string, rawRefs []string, createdAt int64) error {
	if tx == nil {
		return errors.New("db: nil tx")
	}
	if ownerKind == "" || ownerID == "" {
		return errors.New("db: empty blob_refs owner")
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM blob_refs WHERE owner_kind = ? AND owner_id = ?;`,
		ownerKind, ownerID,
	); err != nil {
		return fmt.Errorf("db: clear blob_refs for %s/%s: %w", ownerKind, ownerID, err)
	}
	for _, sha := range ExtractNormalizedSHA256Refs(rawRefs...) {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
			SELECT ?, ?, ?, ?
			WHERE EXISTS (SELECT 1 FROM attachments WHERE sha256 = ?);`,
			sha, ownerKind, ownerID, createdAt, sha,
		); err != nil {
			return fmt.Errorf("db: insert blob_refs %s for %s/%s: %w", sha, ownerKind, ownerID, err)
		}
	}
	return nil
}

// NormalizeHashListJSON normalizes each SHA-256 reference to bare 64-char lowercase hex
// and encodes the result as a JSON string array.
func NormalizeHashListJSON(raw []string) (string, error) {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		norm, err := blobs.NormalizeSHA256Hex(item)
		if err != nil {
			return "", err
		}
		out = append(out, norm)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("db: marshal hash list: %w", err)
	}
	return string(encoded), nil
}

// RecordAttachment inserts CAS blob metadata into attachments idempotently, refreshing
// created_at monotonically on conflict so re-spilled blobs renew their GC grace window.
func (s *Store) RecordAttachment(ctx context.Context, rec blobs.Record, createdAt int64) error {
	norm, err := blobs.NormalizeSHA256Hex(rec.SHA256)
	if err != nil {
		return err
	}
	if _, err := s.writer.ExecContext(ctx, `
		INSERT INTO attachments(sha256, mime_type, byte_size, compression, storage_rel_path, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha256) DO UPDATE SET created_at = MAX(attachments.created_at, excluded.created_at);`,
		norm, rec.MIMEType, rec.ByteSize, rec.Compression, rec.StorageRelPath, createdAt,
	); err != nil {
		return fmt.Errorf("db: insert attachment: %w", err)
	}
	return nil
}

// ErrNilBlobStore is returned by PutAndRecordBlob when the Store was opened without a blob store.
var ErrNilBlobStore = errors.New("db: blob store is nil")

// PutAndRecordBlob writes data to the CAS blob store and records its attachment row.
func (s *Store) PutAndRecordBlob(ctx context.Context, data []byte, mimeType string) (blobs.Record, error) {
	if s.blobs == nil {
		return blobs.Record{}, ErrNilBlobStore
	}
	rec, err := s.blobs.PutBytes(ctx, data, mimeType)
	if err != nil {
		return blobs.Record{}, fmt.Errorf("db: put blob: %w", err)
	}
	nowUnix := int64(0)
	if s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}
	if err := s.RecordAttachment(ctx, rec, nowUnix); err != nil {
		return blobs.Record{}, err
	}
	return rec, nil
}

// UpdateCheckpointChangedFiles updates checkpoints.changed_files_text and synchronizes events_fts.
func (s *Store) UpdateCheckpointChangedFiles(ctx context.Context, sessionID string, turnSeq int, changedFilesText string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpdateCheckpointChangedFiles tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx,
		`UPDATE checkpoints SET changed_files_text = ? WHERE session_id = ? AND turn_seq = ?;`,
		changedFilesText, sessionID, turnSeq,
	); err != nil {
		return fmt.Errorf("db: update checkpoint changed_files_text: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE events_fts SET changed_files_text = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ? AND turn_seq = ?);`,
		changedFilesText, sessionID, turnSeq,
	); err != nil {
		return fmt.Errorf("db: sync events_fts changed_files_text: %w", err)
	}
	if err := resyncEventShortTokensForTurnTx(ctx, tx, sessionID, turnSeq, changedFilesText); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateCheckpointChangedFiles tx: %w", err)
	}
	return nil
}

// CheckpointRecord represents a row persisted into checkpoints with normalized bare 64-hex blob refs.
type CheckpointRecord struct {
	SessionID                 string
	TurnSeq                   int
	UserPromptRaw             string
	PreTreeSHA                *string
	PostTreeSHA               *string
	AgentCreatedUntrackedJSON string
	SkippedPathsJSON          string
	ChangedFilesText          string
	VerificationStatus        string
	AutonomousDecisionsJSON   string
	VisualManifestSHA256      *string
	EvidenceBlobHashes        []string
	CreatedAt                 int64
}

func normalizeAutonomousDecisionsJSON(raw string) (decisionsJSON string, hasDecisions bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "[]", false, nil
	}
	if !json.Valid([]byte(trimmed)) {
		return "", false, fmt.Errorf("db: invalid autonomous_decisions_json")
	}
	return trimmed, trimmed != "[]", nil
}

// UpsertCheckpointAutonomousDecisions inserts or updates checkpoints.autonomous_decisions_json
// for (sessionID, turnSeq), ensuring autonomous decisions are never lost when no checkpoint row existed yet.
func (s *Store) UpsertCheckpointAutonomousDecisions(
	ctx context.Context,
	sessionID string,
	turnSeq int,
	userPromptRaw, decisionsJSON string,
	createdAt int64,
) (retErr error) {
	trimmed := strings.TrimSpace(decisionsJSON)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("db: invalid autonomous_decisions_json")
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpsertCheckpointAutonomousDecisions tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?;`, sessionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
		}
		return fmt.Errorf("db: query session for autonomous decisions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO checkpoints(session_id, turn_seq, user_prompt_raw, autonomous_decisions_json, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(session_id, turn_seq) DO UPDATE SET
			autonomous_decisions_json = excluded.autonomous_decisions_json;`,
		sessionID, turnSeq, userPromptRaw, trimmed, createdAt,
	); err != nil {
		return fmt.Errorf("db: upsert checkpoint autonomous decisions: %w", err)
	}
	var manifest, evidence sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT visual_manifest_sha256, evidence_blob_hashes_json FROM checkpoints WHERE session_id = ? AND turn_seq = ?;`,
		sessionID, turnSeq,
	).Scan(&manifest, &evidence); err != nil {
		return fmt.Errorf("db: reload checkpoint blob refs: %w", err)
	}
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerCheckpoint, checkpointBlobRefOwnerID(sessionID, turnSeq),
		[]string{manifest.String, evidence.String, trimmed}, createdAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpsertCheckpointAutonomousDecisions tx: %w", err)
	}
	return nil
}

// UpsertCheckpoint inserts or replaces a checkpoint row while normalizing all SHA-256 refs to bare 64-hex
// and synchronizing events_fts.changed_files_text in the same transaction.
func (s *Store) UpsertCheckpoint(ctx context.Context, cp CheckpointRecord) (retErr error) {
	var visualSHA sql.NullString
	if cp.VisualManifestSHA256 != nil && *cp.VisualManifestSHA256 != "" {
		norm, err := blobs.NormalizeSHA256Hex(*cp.VisualManifestSHA256)
		if err != nil {
			return err
		}
		visualSHA = sql.NullString{String: norm, Valid: true}
	}
	evidenceJSON, err := NormalizeHashListJSON(cp.EvidenceBlobHashes)
	if err != nil {
		return err
	}
	decisionsJSON, hasDecisions, err := normalizeAutonomousDecisionsJSON(cp.AutonomousDecisionsJSON)
	if err != nil {
		return err
	}
	status := cp.VerificationStatus
	if status == "" {
		status = "none"
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpsertCheckpoint tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO checkpoints(
			session_id, turn_seq, user_prompt_raw, pre_tree_sha, post_tree_sha,
			changed_files_text, verification_status, autonomous_decisions_json,
			visual_manifest_sha256, evidence_blob_hashes_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, turn_seq) DO UPDATE SET
			pre_tree_sha = excluded.pre_tree_sha,
			post_tree_sha = excluded.post_tree_sha,
			changed_files_text = excluded.changed_files_text,
			verification_status = excluded.verification_status,
			autonomous_decisions_json = CASE WHEN ? THEN excluded.autonomous_decisions_json ELSE checkpoints.autonomous_decisions_json END,
			visual_manifest_sha256 = excluded.visual_manifest_sha256,
			evidence_blob_hashes_json = excluded.evidence_blob_hashes_json;`,
		cp.SessionID, cp.TurnSeq, cp.UserPromptRaw, cp.PreTreeSHA, cp.PostTreeSHA,
		cp.ChangedFilesText, status, decisionsJSON, visualSHA, evidenceJSON, cp.CreatedAt,
		hasDecisions,
	); err != nil {
		return fmt.Errorf("db: upsert checkpoint: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE events_fts SET changed_files_text = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ? AND turn_seq = ?);`,
		cp.ChangedFilesText, cp.SessionID, cp.TurnSeq,
	); err != nil {
		return fmt.Errorf("db: sync events_fts changed_files_text: %w", err)
	}
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerCheckpoint, checkpointBlobRefOwnerID(cp.SessionID, cp.TurnSeq),
		[]string{visualSHA.String, evidenceJSON}, cp.CreatedAt); err != nil {
		return err
	}
	if err := resyncEventShortTokensForTurnTx(ctx, tx, cp.SessionID, cp.TurnSeq, cp.ChangedFilesText); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpsertCheckpoint tx: %w", err)
	}
	return nil
}

// UpsertTurnCheckpoint persists a turn checkpoint including agent-created untracked
// and skipped-path JSON lists while synchronizing events_fts.changed_files_text.
func (s *Store) UpsertTurnCheckpoint(ctx context.Context, cp CheckpointRecord) (retErr error) {
	status := cp.VerificationStatus
	if status == "" {
		status = "none"
	}
	agentJSON := cp.AgentCreatedUntrackedJSON
	if agentJSON == "" {
		agentJSON = "[]"
	}
	if !json.Valid([]byte(agentJSON)) {
		return fmt.Errorf("db: invalid agent_created_untracked_json")
	}
	skippedJSON := cp.SkippedPathsJSON
	if skippedJSON == "" {
		skippedJSON = "[]"
	}
	if !json.Valid([]byte(skippedJSON)) {
		return fmt.Errorf("db: invalid skipped_paths_json")
	}
	decisionsJSON, hasDecisions, err := normalizeAutonomousDecisionsJSON(cp.AutonomousDecisionsJSON)
	if err != nil {
		return err
	}
	var visualSHA sql.NullString
	if cp.VisualManifestSHA256 != nil && *cp.VisualManifestSHA256 != "" {
		norm, err := blobs.NormalizeSHA256Hex(*cp.VisualManifestSHA256)
		if err != nil {
			return err
		}
		visualSHA = sql.NullString{String: norm, Valid: true}
	}
	hasEvidence := len(cp.EvidenceBlobHashes) > 0
	evidenceJSON := "[]"
	if hasEvidence {
		var err error
		evidenceJSON, err = NormalizeHashListJSON(cp.EvidenceBlobHashes)
		if err != nil {
			return err
		}
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpsertTurnCheckpoint tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO checkpoints(
			session_id, turn_seq, user_prompt_raw, pre_tree_sha, post_tree_sha,
			agent_created_untracked_json, skipped_paths_json, changed_files_text,
			verification_status, autonomous_decisions_json, visual_manifest_sha256,
			evidence_blob_hashes_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, turn_seq) DO UPDATE SET
			user_prompt_raw = excluded.user_prompt_raw,
			pre_tree_sha = excluded.pre_tree_sha,
			post_tree_sha = excluded.post_tree_sha,
			agent_created_untracked_json = excluded.agent_created_untracked_json,
			skipped_paths_json = excluded.skipped_paths_json,
			changed_files_text = excluded.changed_files_text,
			verification_status = excluded.verification_status,
			autonomous_decisions_json = CASE WHEN ? THEN excluded.autonomous_decisions_json ELSE checkpoints.autonomous_decisions_json END,
			visual_manifest_sha256 = COALESCE(excluded.visual_manifest_sha256, checkpoints.visual_manifest_sha256),
			evidence_blob_hashes_json = CASE WHEN ? THEN excluded.evidence_blob_hashes_json ELSE checkpoints.evidence_blob_hashes_json END,
			created_at = excluded.created_at;`,
		cp.SessionID, cp.TurnSeq, cp.UserPromptRaw, cp.PreTreeSHA, cp.PostTreeSHA,
		agentJSON, skippedJSON, cp.ChangedFilesText, status, decisionsJSON, visualSHA, evidenceJSON, cp.CreatedAt,
		hasDecisions, hasEvidence,
	); err != nil {
		return fmt.Errorf("db: upsert turn checkpoint: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE events_fts SET changed_files_text = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ? AND turn_seq = ?);`,
		cp.ChangedFilesText, cp.SessionID, cp.TurnSeq,
	); err != nil {
		return fmt.Errorf("db: sync events_fts changed_files_text: %w", err)
	}
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerCheckpoint, checkpointBlobRefOwnerID(cp.SessionID, cp.TurnSeq),
		[]string{visualSHA.String, evidenceJSON}, cp.CreatedAt); err != nil {
		return err
	}
	if err := resyncEventShortTokensForTurnTx(ctx, tx, cp.SessionID, cp.TurnSeq, cp.ChangedFilesText); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpsertTurnCheckpoint tx: %w", err)
	}
	return nil
}

// UpdateCheckpointVisualEvidence updates checkpoints.visual_manifest_sha256,
// evidence_blob_hashes_json, and verification_status with canonical bare 64-hex digests and
// re-synchronizes the checkpoint's blob_refs rows in the same transaction.
func (s *Store) UpdateCheckpointVisualEvidence(
	ctx context.Context,
	sessionID string,
	turnSeq int,
	manifestSHA256 *string,
	evidenceBlobHashes []string,
	verificationStatus string,
) (retErr error) {
	var manifestPtr *string
	if manifestSHA256 != nil && *manifestSHA256 != "" {
		norm, err := blobs.NormalizeSHA256Hex(*manifestSHA256)
		if err != nil {
			return err
		}
		manifestPtr = &norm
	}
	hashesJSON, err := NormalizeHashListJSON(evidenceBlobHashes)
	if err != nil {
		return err
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpdateCheckpointVisualEvidence tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		UPDATE checkpoints
		SET visual_manifest_sha256 = ?, evidence_blob_hashes_json = ?, verification_status = ?
		WHERE session_id = ? AND turn_seq = ?;`,
		manifestPtr, hashesJSON, verificationStatus, sessionID, turnSeq,
	); err != nil {
		return fmt.Errorf("db: update checkpoint visual evidence: %w", err)
	}
	var createdAt int64
	if err := tx.QueryRowContext(ctx,
		`SELECT created_at FROM checkpoints WHERE session_id = ? AND turn_seq = ?;`,
		sessionID, turnSeq,
	).Scan(&createdAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("db: query checkpoint created_at: %w", err)
	}
	manifest := ""
	if manifestPtr != nil {
		manifest = *manifestPtr
	}
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerCheckpoint, checkpointBlobRefOwnerID(sessionID, turnSeq),
		[]string{manifest, hashesJSON}, createdAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateCheckpointVisualEvidence tx: %w", err)
	}
	return nil
}

// PromptQueueRecord represents a queued or steered prompt item with normalized bare 64-hex attachment hashes.
type PromptQueueRecord struct {
	ID               string
	SessionID        string
	Mode             string
	Content          string
	AttachmentHashes []string
	Position         int
	CreatedAt        int64
}

// InsertPromptQueueItem inserts a prompt_queue row normalizing attachment_hashes to bare 64-hex,
// computing position atomically inside the writer SQL statement as COALESCE(MAX(position), 0) + 1,
// and registering the attachment digests in blob_refs within the same transaction.
func (s *Store) InsertPromptQueueItem(ctx context.Context, item PromptQueueRecord) (retErr error) {
	hashesJSON, err := NormalizeHashListJSON(item.AttachmentHashes)
	if err != nil {
		return err
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin InsertPromptQueueItem tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO prompt_queue(id, session_id, mode, content, attachment_hashes, position, created_at)
		VALUES (?, ?, ?, ?, ?, (SELECT COALESCE(MAX(position), 0) + 1 FROM prompt_queue WHERE session_id = ?), ?);`,
		item.ID, item.SessionID, item.Mode, item.Content, hashesJSON, item.SessionID, item.CreatedAt,
	); err != nil {
		return fmt.Errorf("db: insert prompt_queue: %w", err)
	}
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerPromptQueue, item.ID, []string{hashesJSON}, item.CreatedAt); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit InsertPromptQueueItem tx: %w", err)
	}
	return nil
}

// GCUnreferencedBlobs deletes attachments older than graceSec that are absent from the
// normalized blob_refs ledger (which every blob-bearing table maintains through triggers and
// SyncBlobRefsTx) and removes their CAS files.
func (s *Store) GCUnreferencedBlobs(ctx context.Context, nowUnix, graceSec int64) (deleted int, retErr error) {
	cutoff := nowUnix - graceSec
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("db: begin GCUnreferencedBlobs tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	type candidate struct {
		sha     string
		relPath string
	}
	const unrefCond = `
		a.created_at < ?
		AND NOT EXISTS (SELECT 1 FROM blob_refs br WHERE br.sha256 = a.sha256)`

	rows, err := tx.QueryContext(ctx,
		`SELECT a.sha256, a.storage_rel_path FROM attachments a WHERE `+unrefCond+`;`,
		cutoff,
	)
	if err != nil {
		return 0, fmt.Errorf("db: query unreferenced blobs: %w", err)
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.sha, &c.relPath); err != nil {
			cerr := rows.Close()
			return 0, errors.Join(fmt.Errorf("db: scan unreferenced blob: %w", err), cerr)
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		cerr := rows.Close()
		return 0, errors.Join(fmt.Errorf("db: iterate unreferenced blobs: %w", err), cerr)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("db: close GC rows: %w", err)
	}

	deleted = 0
	for _, c := range cands {
		res, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE sha256 = ?;`, c.sha)
		if err != nil {
			return 0, fmt.Errorf("db: delete attachment %s: %w", c.sha, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("db: gc delete rows affected %s: %w", c.sha, err)
		}
		if n > 0 {
			deleted++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("db: commit GCUnreferencedBlobs tx: %w", err)
	}

	if s.blobs != nil {
		var fsErrs []error
		for _, c := range cands {
			s.invokeGCBeforeUnlinkHook(ctx, c.sha)
			// Re-check every live CAS reference source immediately before deleting the
			// blob file so a concurrent upload or row insert that re-referenced the same
			// SHA-256 between tx.Commit() and s.blobs.Delete() can never lose its file.
			// Fail closed on re-check error and preserve the file.
			referenced, rerr := s.isBlobHashReferenced(ctx, c.sha)
			if rerr != nil {
				fsErrs = append(fsErrs, fmt.Errorf("db: recheck unreferenced blob %s: %w", c.sha, rerr))
				continue
			}
			if referenced {
				continue
			}
			if err := s.blobs.Delete(c.relPath); err != nil && !errors.Is(err, blobs.ErrBlobNotFound) {
				fsErrs = append(fsErrs, err)
			}
		}
		if len(fsErrs) > 0 {
			return deleted, errors.Join(fsErrs...)
		}
	}
	return deleted, nil
}

// collectProtectedBlobHashes returns every SHA-256 that orphan-file GC must never unlink:
// rows in attachments, every digest in the blob_refs ledger, every hash referenced by a live
// reference source column, and every digest embedded in the free-form prompt_drafts,
// handoff_cards, and knowledge_proposals text columns.
func (s *Store) collectProtectedBlobHashes(ctx context.Context) (map[string]bool, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT sha256 FROM attachments
		UNION SELECT sha256 FROM blob_refs
		UNION SELECT payload_blob_sha256 FROM events WHERE payload_blob_sha256 IS NOT NULL
		UNION SELECT visual_manifest_sha256 FROM checkpoints WHERE visual_manifest_sha256 IS NOT NULL
		UNION SELECT visual_manifest_sha256 FROM flow_nodes WHERE visual_manifest_sha256 IS NOT NULL
		UNION SELECT payload_blob_sha256 FROM swarm_entries WHERE payload_blob_sha256 IS NOT NULL
		UNION SELECT j.value
			FROM checkpoints c,
				json_each(CASE WHEN c.evidence_blob_hashes_json IS NOT NULL
				                    AND json_valid(c.evidence_blob_hashes_json)
				                    AND json_type(c.evidence_blob_hashes_json) = 'array'
				               THEN c.evidence_blob_hashes_json ELSE '[]' END) j
		UNION SELECT j.value
			FROM swarm_members sm,
				json_each(CASE WHEN sm.spilled_blob_hashes_json IS NOT NULL
				                    AND json_valid(sm.spilled_blob_hashes_json)
				                    AND json_type(sm.spilled_blob_hashes_json) = 'array'
				               THEN sm.spilled_blob_hashes_json ELSE '[]' END) j
		UNION SELECT j.value
			FROM prompt_queue pq,
				json_each(CASE WHEN pq.attachment_hashes IS NOT NULL
				                    AND json_valid(pq.attachment_hashes)
				                    AND json_type(pq.attachment_hashes) = 'array'
				               THEN pq.attachment_hashes ELSE '[]' END) j
		UNION SELECT j.value
			FROM events e,
				json_each(CASE WHEN e.payload_json IS NOT NULL
				                    AND json_valid(e.payload_json)
				                    AND json_type(e.payload_json, '$.attachment_hashes') = 'array'
				               THEN e.payload_json ELSE '{}' END,
				          '$.attachment_hashes') j;`,
	)
	if err != nil {
		return nil, fmt.Errorf("db: query protected blob hashes: %w", err)
	}
	known := make(map[string]bool)
	for rows.Next() {
		var sha sql.NullString
		if serr := rows.Scan(&sha); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan protected blob hash: %w", serr), cerr)
		}
		if sha.Valid && sha.String != "" {
			known[sha.String] = true
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate protected blob hashes: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close protected blob hash rows: %w", cerr)
	}
	// prompt_drafts.payload_json, handoff_cards.card_json, and the knowledge_proposals text
	// columns may embed bare or prefixed digests anywhere, so scan them in Go.
	textRows, err := s.reader.QueryContext(ctx, `
		SELECT payload_json FROM prompt_drafts
		UNION ALL SELECT card_json FROM handoff_cards
		UNION ALL SELECT title || ' ' || cue || ' ' || lesson || ' ' || evidence_json || ' ' ||
		                 proposed_content || ' ' || target_path || ' ' || lint_report || ' ' ||
		                 critic_notes || ' ' || adjudication_json
		         FROM knowledge_proposals;`)
	if err != nil {
		return nil, fmt.Errorf("db: query protected blob text refs: %w", err)
	}
	for textRows.Next() {
		var text sql.NullString
		if serr := textRows.Scan(&text); serr != nil {
			cerr := textRows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan protected blob text ref: %w", serr), cerr)
		}
		if !text.Valid || text.String == "" {
			continue
		}
		for _, sha := range ExtractNormalizedSHA256Refs(text.String) {
			known[sha] = true
		}
	}
	if rerr := textRows.Err(); rerr != nil {
		cerr := textRows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate protected blob text refs: %w", rerr), cerr)
	}
	if cerr := textRows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close protected blob text ref rows: %w", cerr)
	}
	return known, nil
}

// isBlobHashReferenced reports whether sha is still referenced by any live CAS reference
// source covered by collectProtectedBlobHashes (attachments, blob_refs, events payload
// blob/attachment hashes, checkpoints, flow_nodes, prompt_queue, swarm_entries, swarm_members,
// and the prompt_drafts/handoff_cards/knowledge_proposals text columns). It is used as an
// immediate pre-unlink re-check in GCOrphanedBlobFiles so a reference recorded after the
// protection snapshot can never lose its blob file.
func (s *Store) isBlobHashReferenced(ctx context.Context, sha string) (bool, error) {
	if strings.TrimSpace(sha) == "" {
		return false, nil
	}
	rows, err := s.writer.QueryContext(ctx, `
		SELECT 1 WHERE EXISTS (SELECT 1 FROM attachments WHERE sha256 = ?1)
		OR EXISTS (SELECT 1 FROM blob_refs WHERE sha256 = ?1)
		OR EXISTS (SELECT 1 FROM events WHERE payload_blob_sha256 = ?1)
		OR EXISTS (SELECT 1 FROM prompt_drafts WHERE instr(lower(payload_json), ?1) > 0)
		OR EXISTS (SELECT 1 FROM handoff_cards WHERE instr(lower(card_json), ?1) > 0)
		OR EXISTS (
			SELECT 1 FROM knowledge_proposals
			WHERE instr(lower(title || ' ' || cue || ' ' || lesson || ' ' || evidence_json || ' ' ||
			                 proposed_content || ' ' || target_path || ' ' || lint_report || ' ' ||
			                 critic_notes || ' ' || adjudication_json), ?1) > 0
		)
		OR EXISTS (SELECT 1 FROM checkpoints WHERE visual_manifest_sha256 = ?1)
		OR EXISTS (SELECT 1 FROM flow_nodes WHERE visual_manifest_sha256 = ?1)
		OR EXISTS (SELECT 1 FROM swarm_entries WHERE payload_blob_sha256 = ?1)
		OR EXISTS (
			SELECT 1
			FROM checkpoints c,
				json_each(CASE WHEN c.evidence_blob_hashes_json IS NOT NULL
				                    AND json_valid(c.evidence_blob_hashes_json)
				                    AND json_type(c.evidence_blob_hashes_json) = 'array'
				               THEN c.evidence_blob_hashes_json ELSE '[]' END) j
			WHERE j.value = ?1
		)
		OR EXISTS (
			SELECT 1
			FROM swarm_members sm,
				json_each(CASE WHEN sm.spilled_blob_hashes_json IS NOT NULL
				                    AND json_valid(sm.spilled_blob_hashes_json)
				                    AND json_type(sm.spilled_blob_hashes_json) = 'array'
				               THEN sm.spilled_blob_hashes_json ELSE '[]' END) j
			WHERE j.value = ?1
		)
		OR EXISTS (
			SELECT 1
			FROM prompt_queue pq,
				json_each(CASE WHEN pq.attachment_hashes IS NOT NULL
				                    AND json_valid(pq.attachment_hashes)
				                    AND json_type(pq.attachment_hashes) = 'array'
				               THEN pq.attachment_hashes ELSE '[]' END) j
			WHERE j.value = ?1
		)
		OR EXISTS (
			SELECT 1
			FROM events e,
				json_each(CASE WHEN e.payload_json IS NOT NULL
				                    AND json_valid(e.payload_json)
				                    AND json_type(e.payload_json, '$.attachment_hashes') = 'array'
				               THEN e.payload_json ELSE '{}' END,
				          '$.attachment_hashes') j
			WHERE j.value = ?1
		)
		LIMIT 1;`, sha)
	if err != nil {
		return false, fmt.Errorf("db: query blob hash reference: %w", err)
	}
	found := rows.Next()
	if rerr := rows.Err(); rerr != nil {
		return false, errors.Join(fmt.Errorf("db: iterate blob hash reference: %w", rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return false, fmt.Errorf("db: close blob hash reference rows: %w", cerr)
	}
	return found, nil
}

// GCOrphanedBlobFiles removes regular files under <blobs>/sha256/<xx>/ that are older than
// graceSec and have no corresponding row in the attachments table (e.g., from a crash
// between atomic CAS link and SQLite insert). Files whose hash is still referenced by any
// live reference source (events, checkpoints, flow_nodes, prompt_queue, swarm_entries,
// swarm_members) are protected even when the attachments row is missing, mirroring
// GCUnreferencedBlobs so a CAS blob referenced by swarm/events/checkpoints is never deleted
// as an orphan. Each removal re-checks every live CAS reference source (via
// isBlobHashReferenced) immediately before unlinking to close the race with a concurrent
// CAS-deduplicated upload or row insert. Symlinks and non-hex buckets are skipped.
func (s *Store) GCOrphanedBlobFiles(ctx context.Context, nowUnix, graceSec int64) (int, int64, error) {
	if s.blobs == nil || graceSec <= 0 {
		return 0, 0, nil
	}
	shaRoot := filepath.Join(s.blobs.Root(), "sha256")
	buckets, err := os.ReadDir(shaRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("db: read blobs sha256 root: %w", err)
	}

	known, err := s.collectProtectedBlobHashes(ctx)
	if err != nil {
		return 0, 0, err
	}

	cutoff := time.Unix(nowUnix-graceSec, 0)
	pruned := 0
	var prunedBytes int64
	var fsErrs []error

	for _, bucket := range buckets {
		if err := ctx.Err(); err != nil {
			return pruned, prunedBytes, err
		}
		bName := bucket.Name()
		if len(bName) != 2 {
			continue
		}
		bPath := filepath.Join(shaRoot, bName)
		bInfo, bErr := os.Lstat(bPath)
		if bErr != nil || bInfo.Mode()&os.ModeSymlink != 0 || !bInfo.IsDir() {
			continue
		}
		entries, rErr := os.ReadDir(bPath)
		if rErr != nil {
			if !errors.Is(rErr, os.ErrNotExist) {
				fsErrs = append(fsErrs, fmt.Errorf("db: read blob bucket %s: %w", bName, rErr))
			}
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			sha, _, _ := strings.Cut(name, ".")
			if !blobs.IsBareSHA256Hex(sha) || known[sha] {
				continue
			}
			fullPath := filepath.Join(bPath, name)
			st, stErr := os.Lstat(fullPath)
			if stErr != nil {
				if !errors.Is(stErr, os.ErrNotExist) {
					fsErrs = append(fsErrs, fmt.Errorf("db: lstat orphan blob %s: %w", fullPath, stErr))
				}
				continue
			}
			if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
				continue
			}
			if st.ModTime().Before(cutoff) {
				// Re-check every live CAS reference source immediately before unlinking so a
				// concurrent upload or row insert that recorded its reference after the
				// protection snapshot cannot lose its blob file. A re-check failure fails
				// closed and keeps the file.
				referenced, rerr := s.isBlobHashReferenced(ctx, sha)
				if rerr != nil {
					fsErrs = append(fsErrs, fmt.Errorf("db: recheck orphan blob %s: %w", fullPath, rerr))
					continue
				}
				if referenced {
					continue
				}
				if rmErr := os.Remove(fullPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					fsErrs = append(fsErrs, fmt.Errorf("db: remove orphan blob %s: %w", fullPath, rmErr))
					continue
				}
				pruned++
				prunedBytes += st.Size()
			}
		}
	}
	return pruned, prunedBytes, errors.Join(fsErrs...)
}
