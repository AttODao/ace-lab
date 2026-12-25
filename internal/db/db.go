// Package db implements the pure-Go modernc.org/sqlite 3-pool storage layer,
// safe FTS5 trigram search, transactional session promotion, handoff CAS, and CAS blob GC.
package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	_ "modernc.org/sqlite"
)

const (
	// DriverName is the database/sql driver registered by modernc.org/sqlite.
	DriverName = "sqlite"
	// MaxEventSummaryBytes caps events.summary_text before insertion.
	MaxEventSummaryBytes = 16384
	// DefaultBlobGCGraceSec is the 14-day unreferenced blob grace window.
	DefaultBlobGCGraceSec = 14 * 86400
	// GeneralProjectToken is indexed in events_fts.project_tokens for Projectless sessions.
	GeneralProjectToken = "proj:GENERAL"
)

// Sentinel errors returned by Store operations.
var (
	ErrEventSummaryTooLarge     = errors.New("db: event summary exceeds 16384 bytes")
	ErrSessionNotFound          = errors.New("db: session not found")
	ErrSessionBusyCannotPromote = errors.New("db: session busy cannot promote")
	ErrInvalidProjectTransition = errors.New("db: invalid project transition")
	ErrProjectNotFound          = errors.New("db: project not found")
	ErrHandoffNotFound          = errors.New("db: handoff card not found")
	ErrHandoffAlreadyConsumed   = errors.New("db: handoff card already consumed")
	ErrFlowRunNotFound          = errors.New("db: flow run not found")
	ErrFlowNodeNotFound         = errors.New("db: flow node not found")
)

// Option configures Store opening behavior.
type Option func(*openOptions)

type openOptions struct {
	archiveDBPath string
	clock         config.Clock
}

// WithArchiveDBPath configures an optional read-only frozen archive SQLite database.
func WithArchiveDBPath(path string) Option {
	return func(o *openOptions) { o.archiveDBPath = path }
}

// WithClock configures an injectable Clock for timestamps.
func WithClock(clock config.Clock) Option {
	return func(o *openOptions) { o.clock = clock }
}

// Store owns the serialized writer pool, concurrent read-only reader pool, and optional archive pool.
type Store struct {
	writer  *sql.DB
	reader  *sql.DB
	archive *sql.DB
	blobs   *blobs.Store
	clock   config.Clock
	dbPath  string
}

func sqliteFileURI(absPath, query string) string {
	esc := strings.ReplaceAll(absPath, "%", "%25")
	esc = strings.ReplaceAll(esc, "?", "%3f")
	esc = strings.ReplaceAll(esc, "#", "%23")
	return "file:" + esc + "?" + query
}

// Open opens core.db with writer (opened first to establish WAL and run migrations)
// and reader (opened second with query_only=1 and foreign_keys=1).
func Open(ctx context.Context, coreDBPath string, blobStore *blobs.Store, opts ...Option) (store *Store, retErr error) {
	if strings.TrimSpace(coreDBPath) == "" {
		return nil, errors.New("db: empty core DB path")
	}
	var cfg openOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.clock == nil {
		cfg.clock = config.RealClock{}
	}

	absCore, err := filepath.Abs(coreDBPath)
	if err != nil {
		return nil, fmt.Errorf("db: abs core path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absCore), 0o700); err != nil {
		return nil, fmt.Errorf("db: mkdir core dir: %w", err)
	}

	writerDSN := sqliteFileURI(absCore, "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	writer, err := sql.Open(DriverName, writerDSN)
	if err != nil {
		return nil, fmt.Errorf("db: open writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	var reader *sql.DB
	var archive *sql.DB
	defer func() {
		if retErr == nil {
			return
		}
		var closeErrs []error
		if archive != nil {
			if cerr := archive.Close(); cerr != nil {
				closeErrs = append(closeErrs, fmt.Errorf("db: close archive on init error: %w", cerr))
			}
		}
		if reader != nil {
			if cerr := reader.Close(); cerr != nil {
				closeErrs = append(closeErrs, fmt.Errorf("db: close reader on init error: %w", cerr))
			}
		}
		if cerr := writer.Close(); cerr != nil {
			closeErrs = append(closeErrs, fmt.Errorf("db: close writer on init error: %w", cerr))
		}
		retErr = errors.Join(append([]error{retErr}, closeErrs...)...)
	}()

	var journalMode string
	if err := writer.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		return nil, fmt.Errorf("db: query writer journal_mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return nil, fmt.Errorf("db: writer journal_mode = %q, want wal", journalMode)
	}
	var writerFK int
	if err := writer.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&writerFK); err != nil {
		return nil, fmt.Errorf("db: query writer foreign_keys: %w", err)
	}
	if writerFK != 1 {
		return nil, fmt.Errorf("db: writer foreign_keys = %d, want 1", writerFK)
	}

	if err := applyMigrations(ctx, writer, cfg.clock.Now().Unix()); err != nil {
		return nil, err
	}

	readerDSN := sqliteFileURI(absCore, "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
	reader, err = sql.Open(DriverName, readerDSN)
	if err != nil {
		return nil, fmt.Errorf("db: open reader: %w", err)
	}
	readerConns := runtime.GOMAXPROCS(0)
	if readerConns < 4 {
		readerConns = 4
	}
	reader.SetMaxOpenConns(readerConns)

	var readerFK int
	if err := reader.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&readerFK); err != nil {
		return nil, fmt.Errorf("db: query reader foreign_keys: %w", err)
	}
	if readerFK != 1 {
		return nil, fmt.Errorf("db: reader foreign_keys = %d, want 1", readerFK)
	}
	var readerQO int
	if err := reader.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&readerQO); err != nil {
		return nil, fmt.Errorf("db: query reader query_only: %w", err)
	}
	if readerQO != 1 {
		return nil, fmt.Errorf("db: reader query_only = %d, want 1", readerQO)
	}

	if cfg.archiveDBPath != "" {
		if _, statErr := os.Stat(cfg.archiveDBPath); statErr == nil {
			archive, err = OpenReadOnlyArchive(ctx, cfg.archiveDBPath)
			if err != nil {
				return nil, err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("db: stat archive %s: %w", cfg.archiveDBPath, statErr)
		}
	}

	return &Store{
		writer:  writer,
		reader:  reader,
		archive: archive,
		blobs:   blobStore,
		clock:   cfg.clock,
		dbPath:  absCore,
	}, nil
}

// OpenReadOnlyArchive opens an independent immutable read-only pool for a frozen archive DB.
func OpenReadOnlyArchive(ctx context.Context, archivePath string) (*sql.DB, error) {
	absPath, err := filepath.Abs(archivePath)
	if err != nil {
		return nil, fmt.Errorf("db: abs archive path: %w", err)
	}
	dsn := sqliteFileURI(absPath, "mode=ro&immutable=1&_pragma=query_only(1)")
	pool, err := sql.Open(DriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("db: open archive: %w", err)
	}
	pool.SetMaxOpenConns(2)
	var qo int
	if err := pool.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); err != nil {
		cerr := pool.Close()
		return nil, errors.Join(fmt.Errorf("db: query archive query_only: %w", err), cerr)
	}
	if qo != 1 {
		cerr := pool.Close()
		return nil, errors.Join(fmt.Errorf("db: archive query_only = %d, want 1", qo), cerr)
	}
	return pool, nil
}

func applyMigrations(ctx context.Context, writer *sql.DB, nowUnix int64) (retErr error) {
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin migration tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	);`); err != nil {
		return fmt.Errorf("db: create schema_migrations: %w", err)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 1;`).Scan(&count); err != nil {
		return fmt.Errorf("db: check migration v1: %w", err)
	}
	if count == 0 {
		if _, err := tx.ExecContext(ctx, schemaV1SQL); err != nil {
			return fmt.Errorf("db: apply migration v1: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, ?);`, nowUnix); err != nil {
			return fmt.Errorf("db: record migration v1: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit migration tx: %w", err)
	}
	return nil
}

// Writer returns the serialized writer pool.
func (s *Store) Writer() *sql.DB { return s.writer }

// Reader returns the concurrent read-only pool (query_only=1).
func (s *Store) Reader() *sql.DB { return s.reader }

// Archive returns the optional independent read-only archive pool (may be nil).
func (s *Store) Archive() *sql.DB { return s.archive }

// Close closes all database pools cleanly.
func (s *Store) Close() error {
	var errs []error
	if s.archive != nil {
		if err := s.archive.Close(); err != nil {
			errs = append(errs, fmt.Errorf("db: close archive: %w", err))
		}
	}
	if s.reader != nil {
		if err := s.reader.Close(); err != nil {
			errs = append(errs, fmt.Errorf("db: close reader: %w", err))
		}
	}
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("db: close writer: %w", err))
		}
	}
	return errors.Join(errs...)
}

func quoteFTS5Phrase(s string) string {
	clean := strings.ReplaceAll(s, "\x00", "")
	return `"` + strings.ReplaceAll(clean, `"`, `""`) + `"`
}

// BuildFTS5MatchQuery returns an injection-safe FTS5 MATCH expression and any <3-rune
// terms requiring parameterized instr(lower(...), lower(?)) > 0 filtering.
func BuildFTS5MatchQuery(projectMono, userQuery string) (ftsExpr string, shortTerms []string) {
	var clauses []string
	if projectMono != "" && projectMono != "ALL" {
		clauses = append(clauses, "project_tokens:"+quoteFTS5Phrase("proj:"+projectMono))
	}
	for _, term := range strings.Fields(userQuery) {
		clean := strings.ReplaceAll(term, "\x00", "")
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) >= 3 {
			clauses = append(clauses, quoteFTS5Phrase(clean))
		} else {
			shortTerms = append(shortTerms, clean)
		}
	}
	return strings.Join(clauses, " AND "), shortTerms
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

// EventRecord represents a row to insert into events and events_fts.
type EventRecord struct {
	SessionID         string
	TurnSeq           int
	Layer             int
	Kind              string
	SummaryText       string
	ErrorOrCmdExcerpt string
	PayloadJSON       *string
	PayloadBlobSHA256 *string
	CreatedAt         int64
}

// SearchHit represents an event matched by SearchEvents.
type SearchHit struct {
	Seq               int64
	SessionID         string
	TurnSeq           int
	Kind              string
	Title             string
	ProjectTokens     string
	SummaryText       string
	ErrorOrCmdExcerpt string
	ChangedFilesText  string
	CreatedAt         int64
}

// PromoteSessionParams describes a project promotion or linked-project update.
type PromoteSessionParams struct {
	SessionID        string
	PrimaryProjectID *string
	LinkedProjectIDs []string
	WorktreePath     string
	GitBranch        *string
	SummaryText      string
	NowUnix          int64
}

// RecordAttachment inserts CAS blob metadata into attachments idempotently.
func (s *Store) RecordAttachment(ctx context.Context, rec blobs.Record, createdAt int64) error {
	norm, err := blobs.NormalizeSHA256Hex(rec.SHA256)
	if err != nil {
		return err
	}
	if _, err := s.writer.ExecContext(ctx, `
		INSERT INTO attachments(sha256, mime_type, byte_size, compression, storage_rel_path, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(sha256) DO NOTHING;`,
		norm, rec.MIMEType, rec.ByteSize, rec.Compression, rec.StorageRelPath, createdAt,
	); err != nil {
		return fmt.Errorf("db: insert attachment: %w", err)
	}
	return nil
}

func resolveProjectTokensTx(ctx context.Context, tx *sql.Tx, primaryID sql.NullString, linkedJSON string) (string, error) {
	var tokens []string
	seen := make(map[string]bool)
	addTok := func(tok string) {
		if !seen[tok] {
			seen[tok] = true
			tokens = append(tokens, tok)
		}
	}

	if !primaryID.Valid || primaryID.String == "" {
		addTok(GeneralProjectToken)
	} else {
		var mono string
		if err := tx.QueryRowContext(ctx, `SELECT monogram FROM projects WHERE id = ?;`, primaryID.String).Scan(&mono); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", fmt.Errorf("%w: %s", ErrProjectNotFound, primaryID.String)
			}
			return "", fmt.Errorf("db: lookup primary project %s: %w", primaryID.String, err)
		}
		addTok("proj:" + mono)
	}

	if linkedJSON != "" && linkedJSON != "[]" {
		var linked []string
		if err := json.Unmarshal([]byte(linkedJSON), &linked); err != nil {
			return "", fmt.Errorf("db: decode linked_project_ids: %w", err)
		}
		for _, lid := range linked {
			var mono string
			if err := tx.QueryRowContext(ctx, `SELECT monogram FROM projects WHERE id = ?;`, lid).Scan(&mono); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return "", fmt.Errorf("%w: %s", ErrProjectNotFound, lid)
				}
				return "", fmt.Errorf("db: lookup linked project %s: %w", lid, err)
			}
			addTok("proj:" + mono)
		}
	}
	return strings.Join(tokens, " "), nil
}

// InsertEventTx validates summary size, normalizes optional blob SHA-256, and inserts into
// events and events_fts atomically within tx.
func (s *Store) InsertEventTx(ctx context.Context, tx *sql.Tx, ev EventRecord) (int64, error) {
	if len(ev.SummaryText) > MaxEventSummaryBytes {
		return 0, fmt.Errorf("%w: got %d bytes", ErrEventSummaryTooLarge, len(ev.SummaryText))
	}
	var blobSHA sql.NullString
	if ev.PayloadBlobSHA256 != nil && *ev.PayloadBlobSHA256 != "" {
		norm, err := blobs.NormalizeSHA256Hex(*ev.PayloadBlobSHA256)
		if err != nil {
			return 0, err
		}
		blobSHA = sql.NullString{String: norm, Valid: true}
	}
	var payloadJSON sql.NullString
	if ev.PayloadJSON != nil {
		payloadJSON = sql.NullString{String: *ev.PayloadJSON, Valid: true}
	}

	var title string
	var primaryID sql.NullString
	var linkedJSON string
	if err := tx.QueryRowContext(ctx,
		`SELECT title, primary_project_id, linked_project_ids FROM sessions WHERE id = ?;`,
		ev.SessionID,
	).Scan(&title, &primaryID, &linkedJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%w: %s", ErrSessionNotFound, ev.SessionID)
		}
		return 0, fmt.Errorf("db: query session for event: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO events(session_id, turn_seq, layer, kind, summary_text, error_or_cmd_excerpt, payload_json, payload_blob_sha256, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		ev.SessionID, ev.TurnSeq, ev.Layer, ev.Kind, ev.SummaryText, ev.ErrorOrCmdExcerpt, payloadJSON, blobSHA, ev.CreatedAt,
	)
	if err != nil {
		return 0, fmt.Errorf("db: insert event: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("db: event last insert id: %w", err)
	}

	projectTokens, err := resolveProjectTokensTx(ctx, tx, primaryID, linkedJSON)
	if err != nil {
		return 0, err
	}

	var changedFiles string
	if err := tx.QueryRowContext(ctx,
		`SELECT changed_files_text FROM checkpoints WHERE session_id = ? AND turn_seq = ?;`,
		ev.SessionID, ev.TurnSeq,
	).Scan(&changedFiles); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("db: query checkpoint changed_files_text: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
		VALUES (?, ?, ?, ?, ?, ?, ?);`,
		seq, ev.SessionID, projectTokens, title, ev.SummaryText, ev.ErrorOrCmdExcerpt, changedFiles,
	); err != nil {
		return 0, fmt.Errorf("db: insert events_fts: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET last_event_seq = CASE WHEN last_event_seq < ? THEN ? ELSE last_event_seq END,
		    updated_at = CASE WHEN updated_at < ? THEN ? ELSE updated_at END
		WHERE id = ?;`,
		seq, seq, ev.CreatedAt, ev.CreatedAt, ev.SessionID,
	); err != nil {
		return 0, fmt.Errorf("db: update session last_event_seq: %w", err)
	}
	return seq, nil
}

// InsertEvent inserts an event and its FTS5 index row in a single writer transaction.
func (s *Store) InsertEvent(ctx context.Context, ev EventRecord) (seq int64, retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("db: begin InsertEvent tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	seq, err = s.InsertEventTx(ctx, tx, ev)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("db: commit InsertEvent tx: %w", err)
	}
	return seq, nil
}

// UpdateSessionTitle updates sessions.title and synchronizes events_fts.title atomically.
func (s *Store) UpdateSessionTitle(ctx context.Context, sessionID, title string, nowUnix int64) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpdateSessionTitle tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, updated_at = ? WHERE id = ?;`, title, nowUnix, sessionID)
	if err != nil {
		return fmt.Errorf("db: update session title: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: rows affected title: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events_fts SET title = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ?);`, title, sessionID); err != nil {
		return fmt.Errorf("db: sync events_fts title: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateSessionTitle tx: %w", err)
	}
	return nil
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
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateCheckpointChangedFiles tx: %w", err)
	}
	return nil
}

// CheckpointRecord represents a row persisted into checkpoints with normalized bare 64-hex blob refs.
type CheckpointRecord struct {
	SessionID            string
	TurnSeq              int
	UserPromptRaw        string
	PreTreeSHA           *string
	PostTreeSHA          *string
	ChangedFilesText     string
	VerificationStatus   string
	VisualManifestSHA256 *string
	EvidenceBlobHashes   []string
	CreatedAt            int64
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
			changed_files_text, verification_status, visual_manifest_sha256,
			evidence_blob_hashes_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, turn_seq) DO UPDATE SET
			pre_tree_sha = excluded.pre_tree_sha,
			post_tree_sha = excluded.post_tree_sha,
			changed_files_text = excluded.changed_files_text,
			verification_status = excluded.verification_status,
			visual_manifest_sha256 = excluded.visual_manifest_sha256,
			evidence_blob_hashes_json = excluded.evidence_blob_hashes_json;`,
		cp.SessionID, cp.TurnSeq, cp.UserPromptRaw, cp.PreTreeSHA, cp.PostTreeSHA,
		cp.ChangedFilesText, status, visualSHA, evidenceJSON, cp.CreatedAt,
	); err != nil {
		return fmt.Errorf("db: upsert checkpoint: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE events_fts SET changed_files_text = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ? AND turn_seq = ?);`,
		cp.ChangedFilesText, cp.SessionID, cp.TurnSeq,
	); err != nil {
		return fmt.Errorf("db: sync events_fts changed_files_text: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpsertCheckpoint tx: %w", err)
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

// InsertPromptQueueItem inserts a prompt_queue row normalizing attachment_hashes to bare 64-hex.
func (s *Store) InsertPromptQueueItem(ctx context.Context, item PromptQueueRecord) error {
	hashesJSON, err := NormalizeHashListJSON(item.AttachmentHashes)
	if err != nil {
		return err
	}
	if _, err := s.writer.ExecContext(ctx, `
		INSERT INTO prompt_queue(id, session_id, mode, content, attachment_hashes, position, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?);`,
		item.ID, item.SessionID, item.Mode, item.Content, hashesJSON, item.Position, item.CreatedAt,
	); err != nil {
		return fmt.Errorf("db: insert prompt_queue: %w", err)
	}
	return nil
}

// RebuildFTS clears, rebuilds, and optimizes events_fts from core tables in one transaction.
func (s *Store) RebuildFTS(ctx context.Context) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RebuildFTS tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `DELETE FROM events_fts;`); err != nil {
		return fmt.Errorf("db: clear events_fts: %w", err)
	}

	type pendingRow struct {
		seq        int64
		sessionID  string
		primaryID  sql.NullString
		linkedJSON string
		title      string
		summary    string
		excerpt    string
		changed    string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT e.seq, e.session_id, s.primary_project_id, s.linked_project_ids, s.title,
		       e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, '')
		FROM events e
		JOIN sessions s ON s.id = e.session_id
		LEFT JOIN checkpoints cp ON cp.session_id = e.session_id AND cp.turn_seq = e.turn_seq
		ORDER BY e.seq ASC;`)
	if err != nil {
		return fmt.Errorf("db: query events for RebuildFTS: %w", err)
	}
	var batch []pendingRow
	for rows.Next() {
		var r pendingRow
		if err := rows.Scan(&r.seq, &r.sessionID, &r.primaryID, &r.linkedJSON, &r.title, &r.summary, &r.excerpt, &r.changed); err != nil {
			cerr := rows.Close()
			return errors.Join(fmt.Errorf("db: scan event for RebuildFTS: %w", err), cerr)
		}
		batch = append(batch, r)
	}
	if err := rows.Err(); err != nil {
		cerr := rows.Close()
		return errors.Join(fmt.Errorf("db: iterate events for RebuildFTS: %w", err), cerr)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("db: close RebuildFTS rows: %w", err)
	}

	for _, r := range batch {
		toks, err := resolveProjectTokensTx(ctx, tx, r.primaryID, r.linkedJSON)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events_fts(rowid, session_id, project_tokens, title, summary_text, error_or_cmd_excerpt, changed_files_text)
			VALUES (?, ?, ?, ?, ?, ?, ?);`,
			r.seq, r.sessionID, toks, r.title, r.summary, r.excerpt, r.changed,
		); err != nil {
			return fmt.Errorf("db: insert rebuilt events_fts row %d: %w", r.seq, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events_fts(events_fts) VALUES('optimize');`); err != nil {
		return fmt.Errorf("db: optimize events_fts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RebuildFTS tx: %w", err)
	}
	return nil
}

// SearchEvents queries events_fts with injection-safe quoting and <3-rune instr fallback.
func (s *Store) SearchEvents(ctx context.Context, projectMono, userQuery string) ([]SearchHit, error) {
	ftsExpr, shortTerms := BuildFTS5MatchQuery(projectMono, userQuery)
	var where []string
	var args []any

	if ftsExpr != "" {
		where = append(where, "events_fts MATCH ?")
		args = append(args, ftsExpr)
	}
	if projectMono != "" && projectMono != "ALL" {
		// Exact token boundary check prevents trigram substring collisions (e.g. proj:PF matching proj:PFA).
		where = append(where, "instr(' ' || f.project_tokens || ' ', ?) > 0")
		args = append(args, " proj:"+projectMono+" ")
	}
	for _, st := range shortTerms {
		where = append(where, "instr(lower(s.title || ' ' || e.summary_text || ' ' || e.error_or_cmd_excerpt || ' ' || COALESCE(cp.changed_files_text, '')), lower(?)) > 0")
		args = append(args, st)
	}

	var b strings.Builder
	b.WriteString(`
		SELECT e.seq, e.session_id, e.turn_seq, e.kind, s.title, f.project_tokens,
		       e.summary_text, e.error_or_cmd_excerpt, COALESCE(cp.changed_files_text, ''), e.created_at
		FROM events_fts f
		JOIN events e ON e.seq = f.rowid
		JOIN sessions s ON s.id = e.session_id
		LEFT JOIN checkpoints cp ON cp.session_id = e.session_id AND cp.turn_seq = e.turn_seq`)
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY e.seq DESC LIMIT 200;")

	rows, err := s.reader.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("db: search events: %w", err)
	}
	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.Seq, &h.SessionID, &h.TurnSeq, &h.Kind, &h.Title, &h.ProjectTokens,
			&h.SummaryText, &h.ErrorOrCmdExcerpt, &h.ChangedFilesText, &h.CreatedAt); err != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan search hit: %w", err), cerr)
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate search hits: %w", err), cerr)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("db: close search rows: %w", err)
	}
	return hits, nil
}

// PromoteSessionProjectTx atomically updates a session's primary_project_id (NULL->P only),
// linked_project_ids, worktree_path, git_branch, rewrites all historical events_fts project_tokens,
// and records a state_delta event. Filesystem worktree/scratch handling lives outside Layer 1.
func (s *Store) PromoteSessionProjectTx(ctx context.Context, p PromoteSessionParams) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin PromoteSessionProjectTx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	var curPrimary sql.NullString
	var curLinked string
	var curAttention string
	var curWorktree string
	var curBranch sql.NullString
	var curTurnCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT primary_project_id, linked_project_ids, attention_state, worktree_path, git_branch, turn_count
		FROM sessions WHERE id = ?;`, p.SessionID,
	).Scan(&curPrimary, &curLinked, &curAttention, &curWorktree, &curBranch, &curTurnCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrSessionNotFound, p.SessionID)
		}
		return fmt.Errorf("db: query session for promote: %w", err)
	}

	if curAttention == "running" || curAttention == "waiting_exec" {
		return fmt.Errorf("%w: state=%s", ErrSessionBusyCannotPromote, curAttention)
	}

	var curPtr *string
	if curPrimary.Valid && curPrimary.String != "" {
		v := curPrimary.String
		curPtr = &v
	}
	var newPtr *string
	if p.PrimaryProjectID != nil && *p.PrimaryProjectID != "" {
		v := *p.PrimaryProjectID
		newPtr = &v
	}

	switch {
	case curPtr == nil && newPtr != nil:
		// Allowed: NULL -> P promotion.
	case curPtr == nil && newPtr == nil:
		// Allowed: update linked_project_ids on General session.
	case curPtr != nil && newPtr != nil && *curPtr == *newPtr:
		// Allowed: update linked_project_ids on same project.
	default:
		// Forbidden: P -> NULL or P1 -> P2.
		return fmt.Errorf("%w: cannot transition primary project", ErrInvalidProjectTransition)
	}

	// Validate primary and linked project IDs exist.
	var newPrimary sql.NullString
	if newPtr != nil {
		newPrimary = sql.NullString{String: *newPtr, Valid: true}
	}
	dedupLinked := make([]string, 0, len(p.LinkedProjectIDs))
	seenLinked := make(map[string]bool, len(p.LinkedProjectIDs))
	for _, lid := range p.LinkedProjectIDs {
		if lid == "" || seenLinked[lid] || (newPtr != nil && lid == *newPtr) {
			continue
		}
		seenLinked[lid] = true
		dedupLinked = append(dedupLinked, lid)
	}
	linkedBytes, err := json.Marshal(dedupLinked)
	if err != nil {
		return fmt.Errorf("db: marshal linked_project_ids: %w", err)
	}
	linkedJSON := string(linkedBytes)

	newTokens, err := resolveProjectTokensTx(ctx, tx, newPrimary, linkedJSON)
	if err != nil {
		return err
	}

	newWorktree := curWorktree
	if p.WorktreePath != "" {
		newWorktree = p.WorktreePath
	}
	newBranch := curBranch
	if p.GitBranch != nil {
		newBranch = sql.NullString{String: *p.GitBranch, Valid: *p.GitBranch != ""}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET primary_project_id = ?, linked_project_ids = ?, worktree_path = ?, git_branch = ?, updated_at = ?
		WHERE id = ?;`,
		newPrimary, linkedJSON, newWorktree, newBranch, p.NowUnix, p.SessionID,
	); err != nil {
		return fmt.Errorf("db: update promoted session: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE events_fts SET project_tokens = ?
		WHERE rowid IN (SELECT seq FROM events WHERE session_id = ?);`,
		newTokens, p.SessionID,
	); err != nil {
		return fmt.Errorf("db: rewrite events_fts project_tokens: %w", err)
	}

	summary := p.SummaryText
	if summary == "" {
		summary = "Session project updated: " + newTokens
	}
	if _, err := s.InsertEventTx(ctx, tx, EventRecord{
		SessionID:   p.SessionID,
		TurnSeq:     curTurnCount,
		Layer:       1,
		Kind:        "state_delta",
		SummaryText: summary,
		CreatedAt:   p.NowUnix,
	}); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit PromoteSessionProjectTx: %w", err)
	}
	return nil
}

// ConsumeHandoffCard performs an atomic CAS transition pending -> answered for (sessionID, cardID)
// and resolves any matching unresolved outbox_notifications in the same transaction.
func (s *Store) ConsumeHandoffCard(ctx context.Context, sessionID, cardID string, nowUnix int64) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin ConsumeHandoffCard tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE handoff_cards
		SET status = 'answered', resolved_at = ?
		WHERE id = ? AND session_id = ? AND status = 'pending';`,
		nowUnix, cardID, sessionID,
	)
	if err != nil {
		return fmt.Errorf("db: update handoff_cards CAS: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: handoff CAS rows affected: %w", err)
	}
	if n == 0 {
		var status string
		qerr := tx.QueryRowContext(ctx,
			`SELECT status FROM handoff_cards WHERE id = ? AND session_id = ?;`,
			cardID, sessionID,
		).Scan(&status)
		if errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrHandoffNotFound, cardID)
		}
		if qerr != nil {
			return fmt.Errorf("db: inspect handoff_cards status: %w", qerr)
		}
		return fmt.Errorf("%w: status=%s", ErrHandoffAlreadyConsumed, status)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE outbox_notifications
		SET resolved_at = ?
		WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		nowUnix, "session:"+sessionID,
	); err != nil {
		return fmt.Errorf("db: resolve session outbox notifications: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit ConsumeHandoffCard tx: %w", err)
	}
	return nil
}

// DeleteSession deletes a session row relying on SQLite FK CASCADE, events_ad trigger, and SET NULL.
func (s *Store) DeleteSession(ctx context.Context, sessionID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteSession tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?;`, sessionID)
	if err != nil {
		return fmt.Errorf("db: delete session %s: %w", sessionID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete session rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteSession tx: %w", err)
	}
	return nil
}

// DeleteFlowNode clears sessions.flow_node_id references transactionally before deleting nodeID.
func (s *Store) DeleteFlowNode(ctx context.Context, nodeID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteFlowNode tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET flow_node_id = NULL WHERE flow_node_id = ?;`, nodeID); err != nil {
		return fmt.Errorf("db: clear sessions.flow_node_id: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM flow_nodes WHERE id = ?;`, nodeID)
	if err != nil {
		return fmt.Errorf("db: delete flow_node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete flow_node rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteFlowNode tx: %w", err)
	}
	return nil
}

// DeleteFlowRun clears sessions.active_flow_run_id and sessions.flow_node_id references before deleting runID.
func (s *Store) DeleteFlowRun(ctx context.Context, runID string) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteFlowRun tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET active_flow_run_id = NULL, flow_node_id = NULL
		WHERE active_flow_run_id = ?
		   OR flow_node_id IN (SELECT id FROM flow_nodes WHERE run_id = ?);`,
		runID, runID,
	); err != nil {
		return fmt.Errorf("db: clear sessions flow refs: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM flow_runs WHERE id = ?;`, runID)
	if err != nil {
		return fmt.Errorf("db: delete flow_run %s: %w", runID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: delete flow_run rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrFlowRunNotFound, runID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteFlowRun tx: %w", err)
	}
	return nil
}

// GCUnreferencedBlobs deletes attachments older than graceSec that are absent from all
// 5 live reference sources (including flow_nodes.visual_manifest_sha256) and removes their files.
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
		AND NOT EXISTS (SELECT 1 FROM events e WHERE e.payload_blob_sha256 = a.sha256)
		AND NOT EXISTS (SELECT 1 FROM checkpoints c WHERE c.visual_manifest_sha256 = a.sha256)
		AND NOT EXISTS (SELECT 1 FROM checkpoints c, json_each(c.evidence_blob_hashes_json) j WHERE j.value = a.sha256)
		AND NOT EXISTS (SELECT 1 FROM flow_nodes fn WHERE fn.visual_manifest_sha256 = a.sha256)
		AND NOT EXISTS (SELECT 1 FROM prompt_queue pq, json_each(pq.attachment_hashes) j WHERE j.value = a.sha256)`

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

func rollbackInto(tx *sql.Tx, retErr *error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		*retErr = errors.Join(*retErr, fmt.Errorf("db: rollback tx: %w", err))
	}
}
