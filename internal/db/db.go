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
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/oklog/ulid/v2"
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
	// UserSettingsKey is the primary key in app_settings for persisted UserSettings JSON.
	UserSettingsKey = "user_settings_v1"
	// DeletedProjectsKey is the primary key in app_settings for persisted deleted project IDs JSON.
	DeletedProjectsKey = "deleted_project_ids_v1"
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
	ErrProposalNotFound         = errors.New("db: knowledge proposal not found")
	ErrProposalAlreadyResolved  = errors.New("db: knowledge proposal already resolved")
	ErrInvalidProposal          = errors.New("db: invalid knowledge proposal")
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

func verifySQLitePragmas(ctx context.Context, pool *sql.DB, label string, wantQueryOnly, wantFK bool) error {
	if wantFK {
		var fk int
		if err := pool.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil {
			return fmt.Errorf("db: query %s foreign_keys: %w", label, err)
		}
		if fk != 1 {
			return fmt.Errorf("db: %s foreign_keys = %d, want 1", label, fk)
		}
	}
	if wantQueryOnly {
		var qo int
		if err := pool.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); err != nil {
			return fmt.Errorf("db: query %s query_only: %w", label, err)
		}
		if qo != 1 {
			return fmt.Errorf("db: %s query_only = %d, want 1", label, qo)
		}
	}
	return nil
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
	if err := verifySQLitePragmas(ctx, writer, "writer", false, true); err != nil {
		return nil, err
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

	if err := verifySQLitePragmas(ctx, reader, "reader", true, true); err != nil {
		return nil, err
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
	dsn := sqliteFileURI(absPath, "mode=ro&immutable=1&_pragma=foreign_keys(1)&_pragma=query_only(1)")
	pool, err := sql.Open(DriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("db: open archive: %w", err)
	}
	pool.SetMaxOpenConns(2)
	if err := verifySQLitePragmas(ctx, pool, "archive", true, true); err != nil {
		cerr := pool.Close()
		return nil, errors.Join(err, cerr)
	}
	return pool, nil
}

type dbMigration struct {
	version int
	name    string
	apply   func(ctx context.Context, tx *sql.Tx) error
}

var dbMigrations = []dbMigration{
	{
		version: 1,
		name:    "0001_v5_core",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV1SQL); err != nil {
				return fmt.Errorf("db: apply migration v1: %w", err)
			}
			return nil
		},
	},
	{
		version: 2,
		name:    "0002_sessions_effort",
		apply:   applyMigrationV2SessionsEffort,
	},
	{
		version: 3,
		name:    "0003_knowledge_proposals",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV3KnowledgeProposalsSQL); err != nil {
				return fmt.Errorf("db: apply migration v3: %w", err)
			}
			return nil
		},
	},
	{
		version: 4,
		name:    "0004_app_settings",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV4AppSettingsSQL); err != nil {
				return fmt.Errorf("db: apply migration v4: %w", err)
			}
			return nil
		},
	},
	{
		version: 5,
		name:    "0005_knowledge_proposals_sources",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV5KnowledgeProposalsSourcesSQL); err != nil {
				return fmt.Errorf("db: apply migration v5: %w", err)
			}
			return nil
		},
	},
	{
		version: 6,
		name:    "0006_projects_default_links",
		apply:   applyMigrationV6ProjectsDefaultLinks,
	},
}

func hasTableColumnTx(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return false, fmt.Errorf("db: pragma table_info(%s): %w", table, err)
	}
	found := false
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); serr != nil {
			if cerr := rows.Close(); cerr != nil {
				return false, errors.Join(fmt.Errorf("db: scan pragma table_info(%s): %w", table, serr), cerr)
			}
			return false, fmt.Errorf("db: scan pragma table_info(%s): %w", table, serr)
		}
		if name == column {
			found = true
		}
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			return false, errors.Join(fmt.Errorf("db: rows pragma table_info(%s): %w", table, rerr), cerr)
		}
		return false, fmt.Errorf("db: rows pragma table_info(%s): %w", table, rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return false, fmt.Errorf("db: close pragma table_info(%s): %w", table, cerr)
	}
	return found, nil
}

func applyMigrationV2SessionsEffort(ctx context.Context, tx *sql.Tx) error {
	hasEffort, err := hasTableColumnTx(ctx, tx, "sessions", "effort")
	if err != nil {
		return err
	}
	if !hasEffort {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN effort TEXT NOT NULL DEFAULT '';`); err != nil {
			return fmt.Errorf("db: add sessions.effort column: %w", err)
		}
	}
	return nil
}

func applyMigrationV6ProjectsDefaultLinks(ctx context.Context, tx *sql.Tx) error {
	hasDefaultLinks, err := hasTableColumnTx(ctx, tx, "projects", "default_linked_project_ids")
	if err != nil {
		return err
	}
	if !hasDefaultLinks {
		if _, err := tx.ExecContext(ctx, schemaV6ProjectsDefaultLinksSQL); err != nil {
			return fmt.Errorf("db: add projects.default_linked_project_ids column: %w", err)
		}
	}
	return nil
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
	for _, m := range dbMigrations {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?;`, m.version).Scan(&count); err != nil {
			return fmt.Errorf("db: check migration v%d (%s): %w", m.version, m.name, err)
		}
		if count == 0 {
			if err := m.apply(ctx, tx); err != nil {
				return fmt.Errorf("db: migration v%d (%s): %w", m.version, m.name, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?);`, m.version, nowUnix); err != nil {
				return fmt.Errorf("db: record migration v%d (%s): %w", m.version, m.name, err)
			}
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

func rollbackInto(tx *sql.Tx, retErr *error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		*retErr = errors.Join(*retErr, fmt.Errorf("db: rollback tx: %w", err))
	}
}

const (
	defaultProposalListLimit = 50
	maxProposalListLimit     = 200
)

// KnowledgeProposal represents a Phase 1.5 knowledge_proposals row.
type KnowledgeProposal struct {
	ID              string  `json:"id"`
	ProjectID       *string `json:"project_id"`
	SessionID       *string `json:"session_id"`
	SourceKind      string  `json:"source_kind"`
	SourceDedupKey  string  `json:"source_dedup_key"`
	Dimension       string  `json:"dimension"`
	TargetKind      string  `json:"target_kind"`
	TargetPath      string  `json:"target_path"`
	Title           string  `json:"title"`
	Cue             string  `json:"cue"`
	Lesson          string  `json:"lesson"`
	EvidenceJSON    string  `json:"evidence_json"`
	Confidence      string  `json:"confidence"`
	ProposedContent string  `json:"proposed_content"`
	LintStatus      string  `json:"lint_status"`
	LintReport      string  `json:"lint_report"`
	CriticVerdict   string  `json:"critic_verdict"`
	CriticNotes     string  `json:"critic_notes"`
	Status          string  `json:"status"`
	AppliedRef      *string `json:"applied_ref"`
	CreatedAt       int64   `json:"created_at"`
	ResolvedAt      *int64  `json:"resolved_at"`
}

func isValidProposalSourceKind(v string) bool {
	switch v {
	case "gate_recovery", "review_finding", "three_strike", "manual_reflect",
		"tool_failure", "human_unlock", "visual_failure", "handoff_error",
		"flow_repair", "post_apply_rollback":
		return true
	default:
		return false
	}
}

func isValidProposalDimension(v string) bool {
	return v == "INV" || v == "DOM"
}

func isValidProposalTargetKind(v string) bool {
	switch v {
	case "gate", "model_profile", "rule", "skill", "fact":
		return true
	default:
		return false
	}
}

func isValidProposalConfidence(v string) bool {
	switch v {
	case "high", "medium", "low":
		return true
	default:
		return false
	}
}

func isValidProposalLintStatus(v string) bool {
	switch v {
	case "pending", "passed", "failed":
		return true
	default:
		return false
	}
}

func isValidProposalCriticVerdict(v string) bool {
	switch v {
	case "pending", "pass", "fail", "skipped":
		return true
	default:
		return false
	}
}

func isValidProposalStatus(v string) bool {
	switch v {
	case "pending", "approved", "rejected", "applied":
		return true
	default:
		return false
	}
}

func nullableTrimmedString(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	trimmed := strings.TrimSpace(*p)
	if trimmed == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: trimmed, Valid: true}
}

func nullableInt64(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

type proposalRowScanner interface {
	Scan(dest ...any) error
}

const knowledgeProposalSelectColumns = `
	id, project_id, session_id, source_kind, source_dedup_key,
	dimension, target_kind, target_path, title, cue, lesson,
	evidence_json, confidence, proposed_content,
	lint_status, lint_report, critic_verdict, critic_notes,
	status, applied_ref, created_at, resolved_at
`

func scanKnowledgeProposal(sc proposalRowScanner) (KnowledgeProposal, error) {
	var (
		p          KnowledgeProposal
		projectID  sql.NullString
		sessionID  sql.NullString
		appliedRef sql.NullString
		resolvedAt sql.NullInt64
	)
	if err := sc.Scan(
		&p.ID, &projectID, &sessionID, &p.SourceKind, &p.SourceDedupKey,
		&p.Dimension, &p.TargetKind, &p.TargetPath, &p.Title, &p.Cue, &p.Lesson,
		&p.EvidenceJSON, &p.Confidence, &p.ProposedContent,
		&p.LintStatus, &p.LintReport, &p.CriticVerdict, &p.CriticNotes,
		&p.Status, &appliedRef, &p.CreatedAt, &resolvedAt,
	); err != nil {
		return KnowledgeProposal{}, err
	}
	if projectID.Valid {
		v := projectID.String
		p.ProjectID = &v
	}
	if sessionID.Valid {
		v := sessionID.String
		p.SessionID = &v
	}
	if appliedRef.Valid {
		v := appliedRef.String
		p.AppliedRef = &v
	}
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		p.ResolvedAt = &v
	}
	return p, nil
}

// InsertKnowledgeProposal validates and inserts a knowledge proposal idempotently on source_dedup_key.
// On a duplicate source_dedup_key, it returns (false, existingID, nil) without error.
func (s *Store) InsertKnowledgeProposal(ctx context.Context, p KnowledgeProposal) (inserted bool, id string, retErr error) {
	if !isValidProposalSourceKind(p.SourceKind) {
		return false, "", fmt.Errorf("%w: invalid source_kind %q", ErrInvalidProposal, p.SourceKind)
	}
	if strings.TrimSpace(p.SourceDedupKey) == "" {
		return false, "", fmt.Errorf("%w: empty source_dedup_key", ErrInvalidProposal)
	}
	if !isValidProposalDimension(p.Dimension) {
		return false, "", fmt.Errorf("%w: invalid dimension %q", ErrInvalidProposal, p.Dimension)
	}
	if !isValidProposalTargetKind(p.TargetKind) {
		return false, "", fmt.Errorf("%w: invalid target_kind %q", ErrInvalidProposal, p.TargetKind)
	}
	if strings.TrimSpace(p.TargetPath) == "" {
		return false, "", fmt.Errorf("%w: empty target_path", ErrInvalidProposal)
	}
	if strings.TrimSpace(p.Title) == "" {
		return false, "", fmt.Errorf("%w: empty title", ErrInvalidProposal)
	}
	if strings.TrimSpace(p.Lesson) == "" {
		return false, "", fmt.Errorf("%w: empty lesson", ErrInvalidProposal)
	}
	if strings.TrimSpace(p.ProposedContent) == "" {
		return false, "", fmt.Errorf("%w: empty proposed_content", ErrInvalidProposal)
	}

	evidenceJSON := p.EvidenceJSON
	if strings.TrimSpace(evidenceJSON) == "" {
		evidenceJSON = "{}"
	} else if !json.Valid([]byte(evidenceJSON)) {
		return false, "", fmt.Errorf("%w: invalid evidence_json", ErrInvalidProposal)
	}

	confidence := p.Confidence
	if confidence == "" {
		confidence = "medium"
	}
	if !isValidProposalConfidence(confidence) {
		return false, "", fmt.Errorf("%w: invalid confidence %q", ErrInvalidProposal, confidence)
	}

	lintStatus := p.LintStatus
	if lintStatus == "" {
		lintStatus = "pending"
	}
	if !isValidProposalLintStatus(lintStatus) {
		return false, "", fmt.Errorf("%w: invalid lint_status %q", ErrInvalidProposal, lintStatus)
	}

	criticVerdict := p.CriticVerdict
	if criticVerdict == "" {
		criticVerdict = "pending"
	}
	if !isValidProposalCriticVerdict(criticVerdict) {
		return false, "", fmt.Errorf("%w: invalid critic_verdict %q", ErrInvalidProposal, criticVerdict)
	}

	status := p.Status
	if status == "" {
		status = "pending"
	}
	if !isValidProposalStatus(status) {
		return false, "", fmt.Errorf("%w: invalid status %q", ErrInvalidProposal, status)
	}

	proposalID := strings.TrimSpace(p.ID)
	if proposalID == "" {
		proposalID = ulid.Make().String()
	}

	createdAt := p.CreatedAt
	if createdAt == 0 && s.clock != nil {
		createdAt = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, "", fmt.Errorf("db: begin InsertKnowledgeProposal tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO knowledge_proposals (
			id, project_id, session_id, source_kind, source_dedup_key,
			dimension, target_kind, target_path, title, cue, lesson,
			evidence_json, confidence, proposed_content,
			lint_status, lint_report, critic_verdict, critic_notes,
			status, applied_ref, created_at, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_dedup_key) DO NOTHING;`,
		proposalID,
		nullableTrimmedString(p.ProjectID),
		nullableTrimmedString(p.SessionID),
		p.SourceKind,
		p.SourceDedupKey,
		p.Dimension,
		p.TargetKind,
		p.TargetPath,
		p.Title,
		p.Cue,
		p.Lesson,
		evidenceJSON,
		confidence,
		p.ProposedContent,
		lintStatus,
		p.LintReport,
		criticVerdict,
		p.CriticNotes,
		status,
		nullableTrimmedString(p.AppliedRef),
		createdAt,
		nullableInt64(p.ResolvedAt),
	)
	if err != nil {
		return false, "", fmt.Errorf("db: insert knowledge_proposal: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil {
		return false, "", fmt.Errorf("db: insert knowledge_proposal rows affected: %w", err)
	}
	if n == 0 {
		var existingID string
		if qerr := tx.QueryRowContext(ctx,
			`SELECT id FROM knowledge_proposals WHERE source_dedup_key = ?;`,
			p.SourceDedupKey,
		).Scan(&existingID); qerr != nil {
			return false, "", fmt.Errorf("db: lookup deduplicated knowledge_proposal: %w", qerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return false, "", fmt.Errorf("db: commit InsertKnowledgeProposal dedup tx: %w", cerr)
		}
		return false, existingID, nil
	}

	if err := tx.Commit(); err != nil {
		return false, "", fmt.Errorf("db: commit InsertKnowledgeProposal tx: %w", err)
	}
	return true, proposalID, nil
}

// GetKnowledgeProposal fetches a single knowledge proposal by ID from the read-only pool.
func (s *Store) GetKnowledgeProposal(ctx context.Context, id string) (KnowledgeProposal, error) {
	row := s.reader.QueryRowContext(ctx,
		`SELECT `+knowledgeProposalSelectColumns+` FROM knowledge_proposals WHERE id = ?;`,
		id,
	)
	p, err := scanKnowledgeProposal(row)
	if errors.Is(err, sql.ErrNoRows) {
		return KnowledgeProposal{}, fmt.Errorf("%w: %s", ErrProposalNotFound, id)
	}
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: get knowledge_proposal %s: %w", id, err)
	}
	return p, nil
}

// ListKnowledgeProposals lists knowledge proposals from the read-only pool, optionally filtered by status.
// limit <= 0 defaults to 50 and is capped at 200; rows are ordered by created_at DESC, id DESC.
func (s *Store) ListKnowledgeProposals(ctx context.Context, statusFilter string, limit int) ([]KnowledgeProposal, error) {
	if statusFilter != "" && !isValidProposalStatus(statusFilter) {
		return nil, fmt.Errorf("%w: invalid status filter %q", ErrInvalidProposal, statusFilter)
	}
	if limit <= 0 {
		limit = defaultProposalListLimit
	} else if limit > maxProposalListLimit {
		limit = maxProposalListLimit
	}

	var (
		rows *sql.Rows
		err  error
	)
	if statusFilter == "" {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+knowledgeProposalSelectColumns+`
			 FROM knowledge_proposals
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?;`,
			limit,
		)
	} else {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+knowledgeProposalSelectColumns+`
			 FROM knowledge_proposals
			 WHERE status = ?
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?;`,
			statusFilter, limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("db: list knowledge_proposals: %w", err)
	}

	out := make([]KnowledgeProposal, 0)
	for rows.Next() {
		p, serr := scanKnowledgeProposal(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan knowledge_proposals: %w", serr), cerr)
		}
		out = append(out, p)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate knowledge_proposals: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close knowledge_proposals rows: %w", cerr)
	}
	return out, nil
}

// UpdateKnowledgeProposalReview updates lint and critic review columns for an existing proposal.
func (s *Store) UpdateKnowledgeProposalReview(ctx context.Context, id, lintStatus, lintReport, criticVerdict, criticNotes string) (retErr error) {
	if !isValidProposalLintStatus(lintStatus) {
		return fmt.Errorf("%w: invalid lint_status %q", ErrInvalidProposal, lintStatus)
	}
	if !isValidProposalCriticVerdict(criticVerdict) {
		return fmt.Errorf("%w: invalid critic_verdict %q", ErrInvalidProposal, criticVerdict)
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpdateKnowledgeProposalReview tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_proposals
		SET lint_status = ?, lint_report = ?, critic_verdict = ?, critic_notes = ?
		WHERE id = ?;`,
		lintStatus, lintReport, criticVerdict, criticNotes, id,
	)
	if err != nil {
		return fmt.Errorf("db: update knowledge_proposal review %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: update knowledge_proposal review rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrProposalNotFound, id)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateKnowledgeProposalReview tx: %w", err)
	}
	return nil
}

// TransitionKnowledgeProposalStatus performs an atomic SQLite CAS status transition from fromStatus to toStatus.
// When toStatus != "pending", resolved_at is populated from the store clock.
func (s *Store) TransitionKnowledgeProposalStatus(ctx context.Context, id, fromStatus, toStatus string, appliedRef *string) (updated KnowledgeProposal, retErr error) {
	if !isValidProposalStatus(fromStatus) {
		return KnowledgeProposal{}, fmt.Errorf("%w: invalid fromStatus %q", ErrInvalidProposal, fromStatus)
	}
	if !isValidProposalStatus(toStatus) {
		return KnowledgeProposal{}, fmt.Errorf("%w: invalid toStatus %q", ErrInvalidProposal, toStatus)
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: begin TransitionKnowledgeProposalStatus tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	var resolvedAt sql.NullInt64
	if toStatus != "pending" && s.clock != nil {
		resolvedAt = sql.NullInt64{Int64: s.clock.Now().Unix(), Valid: true}
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_proposals
		SET status = ?, applied_ref = ?, resolved_at = ?
		WHERE id = ? AND status = ?;`,
		toStatus, nullableTrimmedString(appliedRef), resolvedAt, id, fromStatus,
	)
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: transition knowledge_proposal %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: transition knowledge_proposal rows affected: %w", err)
	}
	if n == 0 {
		var currentStatus string
		qerr := tx.QueryRowContext(ctx,
			`SELECT status FROM knowledge_proposals WHERE id = ?;`,
			id,
		).Scan(&currentStatus)
		if errors.Is(qerr, sql.ErrNoRows) {
			return KnowledgeProposal{}, fmt.Errorf("%w: %s", ErrProposalNotFound, id)
		}
		if qerr != nil {
			return KnowledgeProposal{}, fmt.Errorf("db: inspect knowledge_proposal status %s: %w", id, qerr)
		}
		return KnowledgeProposal{}, fmt.Errorf("%w: status=%s expected=%s", ErrProposalAlreadyResolved, currentStatus, fromStatus)
	}

	row := tx.QueryRowContext(ctx,
		`SELECT `+knowledgeProposalSelectColumns+` FROM knowledge_proposals WHERE id = ?;`,
		id,
	)
	updated, err = scanKnowledgeProposal(row)
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: reload knowledge_proposal %s: %w", id, err)
	}

	if err := tx.Commit(); err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: commit TransitionKnowledgeProposalStatus tx: %w", err)
	}
	return updated, nil
}

// KnowledgeProposalEdit holds editable fields for a pending knowledge proposal.
type KnowledgeProposalEdit struct {
	Title           string `json:"title"`
	Cue             string `json:"cue"`
	Lesson          string `json:"lesson"`
	Confidence      string `json:"confidence"`
	ProposedContent string `json:"proposed_content"`
	LintStatus      string `json:"lint_status"`
	LintReport      string `json:"lint_report"`
}

// UpdatePendingKnowledgeProposal atomically updates editable fields on a pending knowledge proposal.
// Invalid inputs return ErrInvalidProposal with 0 DB mutations. If the row does not exist it returns
// ErrProposalNotFound; if the row is no longer pending it returns ErrProposalAlreadyResolved.
func (s *Store) UpdatePendingKnowledgeProposal(ctx context.Context, id string, upd KnowledgeProposalEdit) (updated KnowledgeProposal, retErr error) {
	if strings.TrimSpace(upd.Title) == "" {
		return KnowledgeProposal{}, fmt.Errorf("%w: empty title", ErrInvalidProposal)
	}
	if strings.TrimSpace(upd.Lesson) == "" {
		return KnowledgeProposal{}, fmt.Errorf("%w: empty lesson", ErrInvalidProposal)
	}
	if !isValidProposalConfidence(upd.Confidence) {
		return KnowledgeProposal{}, fmt.Errorf("%w: invalid confidence %q", ErrInvalidProposal, upd.Confidence)
	}
	if !isValidProposalLintStatus(upd.LintStatus) {
		return KnowledgeProposal{}, fmt.Errorf("%w: invalid lint_status %q", ErrInvalidProposal, upd.LintStatus)
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: begin UpdatePendingKnowledgeProposal tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_proposals
		SET title = ?, cue = ?, lesson = ?, confidence = ?, proposed_content = ?, lint_status = ?, lint_report = ?
		WHERE id = ? AND status = 'pending';`,
		upd.Title, upd.Cue, upd.Lesson, upd.Confidence, upd.ProposedContent, upd.LintStatus, upd.LintReport, id,
	)
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: update pending knowledge_proposal %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: update pending knowledge_proposal rows affected: %w", err)
	}
	if n == 0 {
		var currentStatus string
		qerr := tx.QueryRowContext(ctx,
			`SELECT status FROM knowledge_proposals WHERE id = ?;`,
			id,
		).Scan(&currentStatus)
		if errors.Is(qerr, sql.ErrNoRows) {
			return KnowledgeProposal{}, fmt.Errorf("%w: %s", ErrProposalNotFound, id)
		}
		if qerr != nil {
			return KnowledgeProposal{}, fmt.Errorf("db: inspect knowledge_proposal status %s: %w", id, qerr)
		}
		return KnowledgeProposal{}, fmt.Errorf("%w: status=%s expected=pending", ErrProposalAlreadyResolved, currentStatus)
	}

	row := tx.QueryRowContext(ctx,
		`SELECT `+knowledgeProposalSelectColumns+` FROM knowledge_proposals WHERE id = ?;`,
		id,
	)
	updated, err = scanKnowledgeProposal(row)
	if err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: reload knowledge_proposal %s: %w", id, err)
	}

	if err := tx.Commit(); err != nil {
		return KnowledgeProposal{}, fmt.Errorf("db: commit UpdatePendingKnowledgeProposal tx: %w", err)
	}
	return updated, nil
}

// LoadUserSettings loads persisted user settings from the read-only pool.
// When no row exists, it returns (config.DefaultUserSettings(), false, nil).
func (s *Store) LoadUserSettings(ctx context.Context) (config.UserSettings, bool, error) {
	var rawJSON string
	err := s.reader.QueryRowContext(
		ctx,
		`SELECT value_json FROM app_settings WHERE key = ?;`,
		UserSettingsKey,
	).Scan(&rawJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return config.DefaultUserSettings(), false, nil
	}
	if err != nil {
		return config.DefaultUserSettings(), false, fmt.Errorf("db: load user settings: %w", err)
	}

	parsed := config.DefaultUserSettings()
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return config.DefaultUserSettings(), false, fmt.Errorf("db: decode user settings: %w", err)
	}
	return config.NormalizeUserSettings(parsed), true, nil
}

// SaveUserSettings normalizes and persists user settings atomically.
func (s *Store) SaveUserSettings(ctx context.Context, settings config.UserSettings, nowUnix int64) (retErr error) {
	clean := config.CloneUserSettings(config.NormalizeUserSettings(settings))
	payload, err := json.Marshal(clean)
	if err != nil {
		return fmt.Errorf("db: marshal user settings: %w", err)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin SaveUserSettings tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_settings(key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at;`,
		UserSettingsKey, string(payload), nowUnix,
	); err != nil {
		return fmt.Errorf("db: save user settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit SaveUserSettings tx: %w", err)
	}
	return nil
}

// DeleteUserSettings removes persisted user settings so subsequent loads return defaults.
func (s *Store) DeleteUserSettings(ctx context.Context) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteUserSettings tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `DELETE FROM app_settings WHERE key = ?;`, UserSettingsKey); err != nil {
		return fmt.Errorf("db: delete user settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteUserSettings tx: %w", err)
	}
	return nil
}

func decodeDeletedProjectIDsJSON(rawJSON string) (map[string]bool, error) {
	var list []string
	if err := json.Unmarshal([]byte(rawJSON), &list); err != nil {
		return nil, fmt.Errorf("db: decode deleted project IDs: %w", err)
	}
	out := make(map[string]bool, len(list))
	for _, id := range list {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			out[trimmed] = true
		}
	}
	return out, nil
}

func encodeDeletedProjectIDsJSON(ids map[string]bool) (string, error) {
	list := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for id, deleted := range ids {
		if !deleted {
			continue
		}
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		list = append(list, trimmed)
	}
	sort.Strings(list)

	payload, err := json.Marshal(list)
	if err != nil {
		return "", fmt.Errorf("db: marshal deleted project IDs: %w", err)
	}
	return string(payload), nil
}

// LoadDeletedProjectIDsTx loads the set of persisted deleted project IDs within tx.
// When no row exists, it returns an empty non-nil map and nil error.
func (s *Store) LoadDeletedProjectIDsTx(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	if tx == nil {
		return nil, errors.New("db: nil tx")
	}
	var rawJSON string
	err := tx.QueryRowContext(
		ctx,
		`SELECT value_json FROM app_settings WHERE key = ?;`,
		DeletedProjectsKey,
	).Scan(&rawJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: load deleted project IDs: %w", err)
	}
	return decodeDeletedProjectIDsJSON(rawJSON)
}

// LoadDeletedProjectIDs loads the set of persisted deleted project IDs from the read-only pool.
// When no row exists, it returns an empty non-nil map and nil error.
func (s *Store) LoadDeletedProjectIDs(ctx context.Context) (map[string]bool, error) {
	var rawJSON string
	err := s.reader.QueryRowContext(
		ctx,
		`SELECT value_json FROM app_settings WHERE key = ?;`,
		DeletedProjectsKey,
	).Scan(&rawJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: load deleted project IDs: %w", err)
	}
	return decodeDeletedProjectIDsJSON(rawJSON)
}

// SaveDeletedProjectIDsTx sorts non-empty deleted project IDs, marshals them as a JSON array,
// and upserts them into app_settings within tx.
func (s *Store) SaveDeletedProjectIDsTx(ctx context.Context, tx *sql.Tx, ids map[string]bool, nowUnix int64) error {
	if tx == nil {
		return errors.New("db: nil tx")
	}
	payload, err := encodeDeletedProjectIDsJSON(ids)
	if err != nil {
		return err
	}
	if nowUnix == 0 && s != nil && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_settings(key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at;`,
		DeletedProjectsKey, payload, nowUnix,
	); err != nil {
		return fmt.Errorf("db: save deleted project IDs: %w", err)
	}
	return nil
}

// SaveDeletedProjectIDs sorts non-empty deleted project IDs, marshals them as a JSON array,
// and upserts them into app_settings atomically.
func (s *Store) SaveDeletedProjectIDs(ctx context.Context, ids map[string]bool, nowUnix int64) (retErr error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin SaveDeletedProjectIDs tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if err := s.SaveDeletedProjectIDsTx(ctx, tx, ids, nowUnix); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit SaveDeletedProjectIDs tx: %w", err)
	}
	return nil
}

// LoadAppSettingJSON loads and unmarshals the JSON value stored under key in app_settings
// from the read-only pool. When no row exists, it returns (false, nil).
func (s *Store) LoadAppSettingJSON(ctx context.Context, key string, dst any) (found bool, err error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return false, errors.New("db: empty app_settings key")
	}
	if dst == nil {
		return false, errors.New("db: nil destination for app_settings load")
	}
	var rawJSON string
	qerr := s.reader.QueryRowContext(
		ctx,
		`SELECT value_json FROM app_settings WHERE key = ?;`,
		k,
	).Scan(&rawJSON)
	if errors.Is(qerr, sql.ErrNoRows) {
		return false, nil
	}
	if qerr != nil {
		return false, fmt.Errorf("db: load app_settings %q: %w", k, qerr)
	}
	if uerr := json.Unmarshal([]byte(rawJSON), dst); uerr != nil {
		return false, fmt.Errorf("db: decode app_settings %q: %w", k, uerr)
	}
	return true, nil
}

// SaveAppSettingJSON marshals val as JSON and atomically upserts it into app_settings
// under key using an immediate writer transaction stamped with the store clock.
func (s *Store) SaveAppSettingJSON(ctx context.Context, key string, val any) (retErr error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return errors.New("db: empty app_settings key")
	}
	payload, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("db: marshal app_settings %q: %w", k, err)
	}
	var nowUnix int64
	if s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin SaveAppSettingJSON tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_settings(key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at;`,
		k, string(payload), nowUnix,
	); err != nil {
		return fmt.Errorf("db: save app_settings %q: %w", k, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit SaveAppSettingJSON tx: %w", err)
	}
	return nil
}

// DeleteAppSettingKey removes key from app_settings inside an immediate writer transaction.
// Deleting a missing key is an idempotent no-op.
func (s *Store) DeleteAppSettingKey(ctx context.Context, key string) (retErr error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return errors.New("db: empty app_settings key")
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin DeleteAppSettingKey tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `DELETE FROM app_settings WHERE key = ?;`, k); err != nil {
		return fmt.Errorf("db: delete app_settings %q: %w", k, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit DeleteAppSettingKey tx: %w", err)
	}
	return nil
}

// ReadAttachmentBlob looks up an attachment in the read-only pool and returns its MIME type
// and decompressed bytes from the configured CAS blob store.
func (s *Store) ReadAttachmentBlob(ctx context.Context, sha256Hex string) (mimeType string, data []byte, err error) {
	if s.blobs == nil {
		return "", nil, ErrNilBlobStore
	}
	norm, err := blobs.NormalizeSHA256Hex(sha256Hex)
	if err != nil {
		return "", nil, err
	}
	var compression, relPath string
	if err := s.reader.QueryRowContext(ctx,
		`SELECT mime_type, compression, storage_rel_path FROM attachments WHERE sha256 = ?;`,
		norm,
	).Scan(&mimeType, &compression, &relPath); err != nil {
		return "", nil, fmt.Errorf("db: read attachment %s: %w", norm, err)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	data, err = s.blobs.Get(relPath, compression)
	if err != nil {
		return "", nil, fmt.Errorf("db: get attachment blob %s: %w", norm, err)
	}
	return mimeType, data, nil
}
