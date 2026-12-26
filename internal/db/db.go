// Package db implements the pure-Go modernc.org/sqlite 3-pool storage layer,
// safe FTS5 trigram search, transactional session promotion, handoff CAS, and CAS blob GC.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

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
