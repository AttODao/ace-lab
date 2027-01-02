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
	"sync"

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
	// MaxDraftUpdatedAtMs caps client-supplied draft updated_at values (2100-01-01T00:00:00Z in ms).
	MaxDraftUpdatedAtMs int64 = 4102444800000
)

// Sentinel errors returned by Store operations.
var (
	ErrEventSummaryTooLarge      = errors.New("db: event summary exceeds 16384 bytes")
	ErrSessionNotFound           = errors.New("db: session not found")
	ErrSessionBusyCannotPromote  = errors.New("db: session busy cannot promote")
	ErrInvalidProjectTransition  = errors.New("db: invalid project transition")
	ErrProjectNotFound           = errors.New("db: project not found")
	ErrHandoffNotFound           = errors.New("db: handoff card not found")
	ErrHandoffAlreadyConsumed    = errors.New("db: handoff card already consumed")
	ErrFlowRunNotFound           = errors.New("db: flow run not found")
	ErrFlowNodeNotFound          = errors.New("db: flow node not found")
	ErrProposalNotFound          = errors.New("db: knowledge proposal not found")
	ErrProposalAlreadyResolved   = errors.New("db: knowledge proposal already resolved")
	ErrInvalidProposal           = errors.New("db: invalid knowledge proposal")
	ErrKnowledgeItemNotFound     = errors.New("db: knowledge item not found")
	ErrInvalidKnowledgeItem      = errors.New("db: invalid knowledge item")
	ErrToolMacroNotFound         = errors.New("db: tool macro not found")
	ErrInvalidToolMacro          = errors.New("db: invalid tool macro")
	ErrInvalidToolCommandLog     = errors.New("db: invalid tool command log")
	ErrAPITokenNotFound          = errors.New("db: api token not found")
	ErrInvalidAPIToken           = errors.New("db: invalid api token")
	ErrShareLinkNotFound         = errors.New("db: share link not found")
	ErrInvalidShareLink          = errors.New("db: invalid share link")
	ErrPeerRoundTripCapExceeded  = errors.New("db: peer mailbox round-trip cap exceeded")
	ErrInvalidPeerMailboxMessage = errors.New("db: invalid peer mailbox message")
	ErrPeerMailboxInactiveState  = errors.New("db: peer mailbox flow run or node is not active")
)

// Pin-specific sentinel errors returned by SetSessionPinned.
var (
	ErrSessionArchivedNotPinnable = errors.New("db: archived session cannot be pinned")
	ErrSideSessionNotPinnable     = errors.New("db: side session cannot be pinned")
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
	writer                 *sql.DB
	reader                 *sql.DB
	archive                *sql.DB
	blobs                  *blobs.Store
	clock                  config.Clock
	dbPath                 string
	peerMailboxULIDMu      sync.Mutex
	peerMailboxULIDEntropy *ulid.MonotonicEntropy
	peerMailboxULIDLastMs  uint64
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
		apply:   applyMigrationV5KnowledgeProposalsSources,
	},
	{
		version: 6,
		name:    "0006_projects_default_links",
		apply:   applyMigrationV6ProjectsDefaultLinks,
	},
	{
		version: 7,
		name:    "0007_learning_loop",
		apply:   applyMigrationV7LearningLoop,
	},
	{
		version: 8,
		name:    "0008_swarm_and_quota",
		apply:   applyMigrationV8SwarmAndQuota,
	},
	{
		version: 9,
		name:    "0009_flow_nodes_composite_pk",
		apply:   applyMigrationV9FlowNodesCompositePK,
	},
	{
		version: 10,
		name:    "0010_passkeys_and_shared_drafts",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV10PasskeysAndDraftsSQL); err != nil {
				return fmt.Errorf("db: apply migration v10: %w", err)
			}
			return nil
		},
	},
	{
		version: 11,
		name:    "0011_session_create_idempotency",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV11SessionCreateIdempotencySQL); err != nil {
				return fmt.Errorf("db: apply migration v11: %w", err)
			}
			return nil
		},
	},
	{
		version: 12,
		name:    "0012_blob_refs_ops_runs_and_fts_norm",
		apply:   applyMigrationV12BlobRefsOpsRunsAndFTSNorm,
	},
	{
		version: 13,
		name:    "0013_session_pin",
		apply:   applyMigrationV13SessionPin,
	},
	{
		version: 14,
		name:    "0014_swarm_review_rounds",
		apply:   applyMigrationV14SwarmReviewRounds,
	},
	{
		version: 15,
		name:    "v15_auth_tokens_and_share_links",
		apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, schemaV15AuthTokensAndShareLinksSQL); err != nil {
				return fmt.Errorf("db: apply migration v15: %w", err)
			}
			return nil
		},
	},
	{
		version: 16,
		name:    "v16_flow_peer_mailbox",
		apply:   applyMigrationV16FlowPeerMailbox,
	},
}

func applyMigrationV16FlowPeerMailbox(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV16FlowPeerMailboxSQL); err != nil {
		return fmt.Errorf("db: apply migration v16: %w", err)
	}
	hasMaxPeerRT, err := hasTableColumnTx(ctx, tx, "flow_runs", "max_peer_round_trips")
	if err != nil {
		return err
	}
	if !hasMaxPeerRT {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE flow_runs ADD COLUMN max_peer_round_trips INTEGER NOT NULL DEFAULT 0;`); err != nil {
			return fmt.Errorf("db: add flow_runs.max_peer_round_trips column: %w", err)
		}
	}
	return nil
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

func applyMigrationV5KnowledgeProposalsSources(ctx context.Context, tx *sql.Tx) error {
	var v7Count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 7;`).Scan(&v7Count); err != nil {
		return fmt.Errorf("db: check v7 marker during v5 migration: %w", err)
	}
	type v7AdjRow struct {
		id               string
		adjudicatedBy    string
		adjudicatedAt    sql.NullInt64
		adjudicationJSON string
	}
	var savedAdj []v7AdjRow
	if v7Count > 0 {
		hasAdjBy, err := hasTableColumnTx(ctx, tx, "knowledge_proposals", "adjudicated_by")
		if err != nil {
			return err
		}
		hasAdjAt, err := hasTableColumnTx(ctx, tx, "knowledge_proposals", "adjudicated_at")
		if err != nil {
			return err
		}
		hasAdjJSON, err := hasTableColumnTx(ctx, tx, "knowledge_proposals", "adjudication_json")
		if err != nil {
			return err
		}
		if hasAdjBy && hasAdjAt && hasAdjJSON {
			rows, qerr := tx.QueryContext(ctx, `SELECT id, adjudicated_by, adjudicated_at, adjudication_json FROM knowledge_proposals;`)
			if qerr != nil {
				return fmt.Errorf("db: snapshot v7 proposal adjudication during v5: %w", qerr)
			}
			for rows.Next() {
				var r v7AdjRow
				if serr := rows.Scan(&r.id, &r.adjudicatedBy, &r.adjudicatedAt, &r.adjudicationJSON); serr != nil {
					cerr := rows.Close()
					return errors.Join(fmt.Errorf("db: scan v7 proposal adjudication during v5: %w", serr), cerr)
				}
				savedAdj = append(savedAdj, r)
			}
			if rerr := rows.Err(); rerr != nil {
				cerr := rows.Close()
				return errors.Join(fmt.Errorf("db: iterate v7 proposal adjudication during v5: %w", rerr), cerr)
			}
			if cerr := rows.Close(); cerr != nil {
				return fmt.Errorf("db: close v7 proposal adjudication rows during v5: %w", cerr)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, schemaV5KnowledgeProposalsSourcesSQL); err != nil {
		return fmt.Errorf("db: apply migration v5: %w", err)
	}

	if v7Count > 0 {
		if err := ensureKnowledgeProposalsV7Columns(ctx, tx); err != nil {
			return err
		}
		for _, r := range savedAdj {
			if _, err := tx.ExecContext(ctx, `
				UPDATE knowledge_proposals
				SET adjudicated_by = ?, adjudicated_at = ?, adjudication_json = ?
				WHERE id = ?;`,
				r.adjudicatedBy, r.adjudicatedAt, r.adjudicationJSON, r.id,
			); err != nil {
				return fmt.Errorf("db: restore v7 proposal adjudication during v5: %w", err)
			}
		}
	}
	return nil
}

func ensureKnowledgeProposalsV7Columns(ctx context.Context, tx *sql.Tx) error {
	alterCols := []struct {
		name string
		ddl  string
	}{
		{
			name: "adjudicated_by",
			ddl:  `ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_by TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "adjudicated_at",
			ddl:  `ALTER TABLE knowledge_proposals ADD COLUMN adjudicated_at INTEGER;`,
		},
		{
			name: "adjudication_json",
			ddl:  `ALTER TABLE knowledge_proposals ADD COLUMN adjudication_json TEXT NOT NULL DEFAULT '{}';`,
		},
	}
	for _, col := range alterCols {
		hasCol, err := hasTableColumnTx(ctx, tx, "knowledge_proposals", col.name)
		if err != nil {
			return err
		}
		if !hasCol {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("db: add knowledge_proposals.%s column: %w", col.name, err)
			}
		}
	}
	return nil
}

func applyMigrationV7LearningLoop(ctx context.Context, tx *sql.Tx) error {
	if err := ensureKnowledgeProposalsV7Columns(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, schemaV7LearningLoopSQL); err != nil {
		return fmt.Errorf("db: apply migration v7 learning loop: %w", err)
	}
	return nil
}

func applyMigrationV8SwarmAndQuota(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV8SwarmAndQuotaSQL); err != nil {
		return fmt.Errorf("db: apply migration v8 swarm and quota: %w", err)
	}
	alterCols := []struct {
		name string
		ddl  string
	}{
		{
			name: "engine_id",
			ddl:  `ALTER TABLE flow_nodes ADD COLUMN engine_id TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "model_id",
			ddl:  `ALTER TABLE flow_nodes ADD COLUMN model_id TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "effort",
			ddl:  `ALTER TABLE flow_nodes ADD COLUMN effort TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "fallback_engine_id",
			ddl:  `ALTER TABLE flow_nodes ADD COLUMN fallback_engine_id TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "fallback_model_id",
			ddl:  `ALTER TABLE flow_nodes ADD COLUMN fallback_model_id TEXT NOT NULL DEFAULT '';`,
		},
		{
			name: "fallback_effort",
			ddl:  `ALTER TABLE flow_nodes ADD COLUMN fallback_effort TEXT NOT NULL DEFAULT '';`,
		},
	}
	for _, col := range alterCols {
		hasCol, err := hasTableColumnTx(ctx, tx, "flow_nodes", col.name)
		if err != nil {
			return err
		}
		if !hasCol {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("db: add flow_nodes.%s column: %w", col.name, err)
			}
		}
	}
	return nil
}

// applyMigrationV9FlowNodesCompositePK rebuilds flow_nodes with PRIMARY KEY (run_id, id) so that
// distinct flow runs may reuse identical node IDs, and rewrites flow_edges / flow_node_meta with
// composite foreign keys against flow_nodes(run_id, id). PRAGMA foreign_keys stays ON for the whole
// migration (it is never toggled, and PRAGMA statements cannot change it inside a transaction), so
// the rebuild stages new tables, copies rows, drops the legacy tables child-first, and renames the
// staging tables into place. SQLite itself rewrites the flow_nodes_v9_new references inside the
// flow_edges / flow_node_meta DDL to flow_nodes when the staging table is renamed.
func applyMigrationV9FlowNodesCompositePK(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV9FlowNodesCompositePKSQL); err != nil {
		return fmt.Errorf("db: create v9 flow_nodes/flow_edges staging tables: %w", err)
	}
	if _, err := tx.ExecContext(ctx, schemaV9FlowNodesCopySQL); err != nil {
		return fmt.Errorf("db: copy flow_nodes rows into v9 staging table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, schemaV9FlowEdgesCopySQL); err != nil {
		return fmt.Errorf("db: copy flow_edges rows into v9 staging table: %w", err)
	}
	hasMeta, err := hasTableTx(ctx, tx, "flow_node_meta")
	if err != nil {
		return err
	}
	if hasMeta {
		if err := rebuildFlowNodeMetaV9Tx(ctx, tx); err != nil {
			return err
		}
	}
	// Legacy tables are dropped child-first (flow_node_meta was dropped by rebuildFlowNodeMetaV9Tx,
	// then flow_edges, then flow_nodes) so ON DELETE CASCADE checks stay satisfied with
	// foreign_keys = ON.
	for _, stmt := range []string{
		`DROP TABLE flow_edges;`,
		`DROP TABLE flow_nodes;`,
		`ALTER TABLE flow_nodes_v9_new RENAME TO flow_nodes;`,
		`ALTER TABLE flow_edges_v9_new RENAME TO flow_edges;`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("db: apply v9 statement %q: %w", stmt, err)
		}
	}
	if hasMeta {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE flow_node_meta_v9_new RENAME TO flow_node_meta;`); err != nil {
			return fmt.Errorf("db: rename flow_node_meta_v9_new to flow_node_meta: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_flow_nodes_run_status ON flow_nodes(run_id, status);`); err != nil {
		return fmt.Errorf("db: recreate idx_flow_nodes_run_status: %w", err)
	}
	checkedTables := []string{"flow_nodes", "flow_edges"}
	if hasMeta {
		checkedTables = append(checkedTables, "flow_node_meta")
	}
	violations, err := foreignKeyViolationsTx(ctx, tx, checkedTables...)
	if err != nil {
		return err
	}
	if len(violations) > 0 {
		return fmt.Errorf("db: migration v9 left %d foreign key violation(s): %s",
			len(violations), strings.Join(violations, "; "))
	}
	return nil
}

// rebuildFlowNodeMetaV9Tx rebuilds an existing flow_node_meta table with a composite foreign key
// (run_id, node_id) -> flow_nodes_v9_new(run_id, id). Columns absent from the legacy table are
// filled with their standard defaults. flow_node_meta is never created here when absent.
func rebuildFlowNodeMetaV9Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV9FlowNodeMetaStagingSQL); err != nil {
		return fmt.Errorf("db: create flow_node_meta_v9_new staging table: %w", err)
	}
	insertCols := make([]string, 0, len(flowNodeMetaV9Columns))
	selectExprs := make([]string, 0, len(flowNodeMetaV9Columns))
	for _, col := range flowNodeMetaV9Columns {
		hasCol, err := hasTableColumnTx(ctx, tx, "flow_node_meta", col.name)
		if err != nil {
			return err
		}
		if hasCol {
			insertCols = append(insertCols, col.name)
			selectExprs = append(selectExprs, "m."+col.name)
			continue
		}
		if col.defaultSQL == "" {
			return fmt.Errorf("db: legacy flow_node_meta is missing required column %q", col.name)
		}
		insertCols = append(insertCols, col.name)
		selectExprs = append(selectExprs, col.defaultSQL)
	}
	copySQL := fmt.Sprintf(`INSERT INTO flow_node_meta_v9_new (%s)
SELECT %s
FROM flow_node_meta m
WHERE EXISTS (
    SELECT 1 FROM flow_nodes_v9_new n
    WHERE n.run_id = m.run_id AND n.id = m.node_id
);`, strings.Join(insertCols, ", "), strings.Join(selectExprs, ", "))
	if _, err := tx.ExecContext(ctx, copySQL); err != nil {
		return fmt.Errorf("db: copy flow_node_meta rows into v9 staging table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE flow_node_meta;`); err != nil {
		return fmt.Errorf("db: drop legacy flow_node_meta: %w", err)
	}
	return nil
}

// flowNodeMetaV9Columns lists every flow_node_meta column in canonical order together with the
// literal default used when a legacy table lacks that column. run_id and node_id are mandatory.
var flowNodeMetaV9Columns = []struct {
	name       string
	defaultSQL string
}{
	{name: "run_id"},
	{name: "node_id"},
	{name: "backend", defaultSQL: "''"},
	{name: "argv_json", defaultSQL: "''"},
	{name: "env_json", defaultSQL: "''"},
	{name: "started_at", defaultSQL: "0"},
	{name: "finished_at", defaultSQL: "0"},
	{name: "exit_code", defaultSQL: "NULL"},
	{name: "output_excerpt", defaultSQL: "''"},
	{name: "git_branch", defaultSQL: "''"},
}

func hasTableTx(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?;`, table).Scan(&count); err != nil {
		return false, fmt.Errorf("db: check sqlite_master for table %s: %w", table, err)
	}
	return count > 0, nil
}

// foreignKeyViolationsTx runs PRAGMA foreign_key_check on each of the given tables and renders
// every violating row. Migration v9 scopes the check to the tables it rebuilt so an unrelated
// pre-existing orphan row in another table cannot abort the upgrade, while every rebuilt table is
// still verified strictly.
func foreignKeyViolationsTx(ctx context.Context, tx *sql.Tx, tables ...string) ([]string, error) {
	var violations []string
	for _, table := range tables {
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`PRAGMA foreign_key_check("%s");`, table))
		if err != nil {
			return nil, fmt.Errorf("db: pragma foreign_key_check(%s): %w", table, err)
		}
		for rows.Next() {
			var (
				tableName string
				rowid     any
				parent    string
				fkid      any
			)
			if serr := rows.Scan(&tableName, &rowid, &parent, &fkid); serr != nil {
				if cerr := rows.Close(); cerr != nil {
					return nil, errors.Join(fmt.Errorf("db: scan pragma foreign_key_check: %w", serr), cerr)
				}
				return nil, fmt.Errorf("db: scan pragma foreign_key_check: %w", serr)
			}
			violations = append(violations, fmt.Sprintf("%s(rowid=%v) references %s(fkid=%v)", tableName, rowid, parent, fkid))
		}
		if rerr := rows.Err(); rerr != nil {
			if cerr := rows.Close(); cerr != nil {
				return nil, errors.Join(fmt.Errorf("db: iterate pragma foreign_key_check: %w", rerr), cerr)
			}
			return nil, fmt.Errorf("db: iterate pragma foreign_key_check: %w", rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			return nil, fmt.Errorf("db: close pragma foreign_key_check: %w", cerr)
		}
	}
	return violations, nil
}

// insertBlobRefsV12Tx registers every digest extracted from rawRefs that exists in attachments
// as a blob_refs row for (ownerKind, ownerID).
func insertBlobRefsV12Tx(ctx context.Context, tx *sql.Tx, ownerKind, ownerID string, rawRefs []string, createdAt int64) error {
	for _, sha := range ExtractNormalizedSHA256Refs(rawRefs...) {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO blob_refs(sha256, owner_kind, owner_id, created_at)
			SELECT ?, ?, ?, ?
			WHERE EXISTS (SELECT 1 FROM attachments WHERE sha256 = ?);`,
			sha, ownerKind, ownerID, createdAt, sha,
		); err != nil {
			return fmt.Errorf("db: backfill blob_refs %s for %s/%s: %w", sha, ownerKind, ownerID, err)
		}
	}
	return nil
}

// applyMigrationV12BlobRefsOpsRunsAndFTSNorm installs the v12 ledger tables and triggers, then
// backfills blob_refs, session_project_tokens, and event_short_tokens while blanking the
// denormalized events_fts title and project_tokens columns. It is idempotent on replay and
// lossless when upgrading a populated v11 database.
func applyMigrationV12BlobRefsOpsRunsAndFTSNorm(ctx context.Context, tx *sql.Tx) error {
	for _, stmt := range []string{
		schemaV12TablesSQL,
		schemaV12SessionProjectTokenTriggersSQL,
		schemaV12BlobRefsDeleteTriggersSQL,
		schemaV12BlobRefsScalarTriggersSQL,
		schemaV12BlobRefsJSONTriggersSQL,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("db: apply migration v12 DDL: %w", err)
		}
	}
	if err := backfillBlobRefsV12Tx(ctx, tx); err != nil {
		return err
	}
	if err := rebuildSessionProjectTokensTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE events_fts SET title = '', project_tokens = '' WHERE rowid > 0;`); err != nil {
		return fmt.Errorf("db: blank events_fts title and project_tokens: %w", err)
	}
	return rebuildEventShortTokensTx(ctx, tx)
}

// backfillBlobRefsV12Tx populates blob_refs from all nine blob-bearing tables in bounded pages
// so the migration never holds a full result set while writing inside the same transaction.
func backfillBlobRefsV12Tx(ctx context.Context, tx *sql.Tx) error {
	if err := backfillBlobRefsV12CoreTx(ctx, tx); err != nil {
		return err
	}
	return backfillBlobRefsV12RemainingTx(ctx, tx)
}

// backfillBlobRefsV12CoreTx backfills blob_refs for events, checkpoints, flow_nodes, and
// prompt_queue.
func backfillBlobRefsV12CoreTx(ctx context.Context, tx *sql.Tx) error {
	type refRow struct {
		keyA, keyB, doc string
		keySeq          int64
		createdAt       int64
	}
	collect := func(rows *sql.Rows, scan func(*sql.Rows, *refRow) error) ([]refRow, error) {
		var batch []refRow
		for rows.Next() {
			var r refRow
			if serr := scan(rows, &r); serr != nil {
				return nil, errors.Join(serr, rows.Close())
			}
			batch = append(batch, r)
		}
		if rerr := rows.Err(); rerr != nil {
			return nil, errors.Join(rerr, rows.Close())
		}
		if cerr := rows.Close(); cerr != nil {
			return nil, cerr
		}
		return batch, nil
	}
	scanEvents := func(rows *sql.Rows, r *refRow) error {
		return rows.Scan(&r.keySeq, &r.keyA, &r.doc, &r.createdAt)
	}
	scanCheckpoints := func(rows *sql.Rows, r *refRow) error {
		return rows.Scan(&r.keyA, &r.keySeq, &r.keyB, &r.doc, &r.createdAt)
	}
	scanFlowNodes := func(rows *sql.Rows, r *refRow) error {
		return rows.Scan(&r.keyA, &r.keyB, &r.doc, &r.createdAt)
	}
	scanPromptQueue := func(rows *sql.Rows, r *refRow) error {
		return rows.Scan(&r.keyA, &r.doc, &r.createdAt)
	}

	var lastSeq int64
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT seq, COALESCE(payload_blob_sha256, ''), COALESCE(payload_json, ''), created_at
			FROM events WHERE seq > ? ORDER BY seq ASC LIMIT 500;`, lastSeq)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query events: %w", err)
		}
		batch, cerr := collect(rows, scanEvents)
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read events: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerEvent, eventBlobRefOwnerID(r.keySeq),
				[]string{r.keyA, r.doc}, r.createdAt); err != nil {
				return err
			}
			lastSeq = r.keySeq
		}
	}

	lastA := ""
	var lastTurn int64
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT session_id, turn_seq, COALESCE(visual_manifest_sha256, ''), evidence_blob_hashes_json, created_at
			FROM checkpoints
			WHERE session_id > ? OR (session_id = ? AND turn_seq > ?)
			ORDER BY session_id ASC, turn_seq ASC LIMIT 500;`, lastA, lastA, lastTurn)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query checkpoints: %w", err)
		}
		batch, cerr := collect(rows, scanCheckpoints)
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read checkpoints: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerCheckpoint,
				checkpointBlobRefOwnerID(r.keyA, int(r.keySeq)), []string{r.keyB, r.doc}, r.createdAt); err != nil {
				return err
			}
			lastA, lastTurn = r.keyA, r.keySeq
		}
	}

	lastA, lastB := "", ""
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT run_id, id, COALESCE(visual_manifest_sha256, ''), updated_at
			FROM flow_nodes
			WHERE run_id > ? OR (run_id = ? AND id > ?)
			ORDER BY run_id ASC, id ASC LIMIT 500;`, lastA, lastA, lastB)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query flow_nodes: %w", err)
		}
		batch, cerr := collect(rows, scanFlowNodes)
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read flow_nodes: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerFlowNode,
				flowNodeBlobRefOwnerID(r.keyA, r.keyB), []string{r.doc}, r.createdAt); err != nil {
				return err
			}
			lastA, lastB = r.keyA, r.keyB
		}
	}

	lastA = ""
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, attachment_hashes, created_at
			FROM prompt_queue WHERE id > ? ORDER BY id ASC LIMIT 500;`, lastA)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query prompt_queue: %w", err)
		}
		batch, cerr := collect(rows, scanPromptQueue)
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read prompt_queue: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerPromptQueue, r.keyA, []string{r.doc}, r.createdAt); err != nil {
				return err
			}
			lastA = r.keyA
		}
	}
	return nil
}

// backfillBlobRefsV12RemainingTx backfills blob_refs for swarm_entries, swarm_members,
// prompt_drafts, handoff_cards, and knowledge_proposals.
func backfillBlobRefsV12RemainingTx(ctx context.Context, tx *sql.Tx) error {
	type refRow struct {
		keyA, keyB string
		refs       []string
		keySeq     int64
		createdAt  int64
	}
	collect := func(rows *sql.Rows, scan func(*sql.Rows, *refRow) error) ([]refRow, error) {
		var batch []refRow
		for rows.Next() {
			var r refRow
			if serr := scan(rows, &r); serr != nil {
				return nil, errors.Join(serr, rows.Close())
			}
			batch = append(batch, r)
		}
		if rerr := rows.Err(); rerr != nil {
			return nil, errors.Join(rerr, rows.Close())
		}
		if cerr := rows.Close(); cerr != nil {
			return nil, cerr
		}
		return batch, nil
	}

	var lastSeq int64
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT seq, COALESCE(payload_blob_sha256, ''), created_at
			FROM swarm_entries WHERE seq > ? ORDER BY seq ASC LIMIT 500;`, lastSeq)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query swarm_entries: %w", err)
		}
		batch, cerr := collect(rows, func(r *sql.Rows, row *refRow) error {
			var scalar string
			if serr := r.Scan(&row.keySeq, &scalar, &row.createdAt); serr != nil {
				return serr
			}
			row.refs = []string{scalar}
			return nil
		})
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read swarm_entries: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerSwarmEntry, eventBlobRefOwnerID(r.keySeq),
				r.refs, r.createdAt); err != nil {
				return err
			}
			lastSeq = r.keySeq
		}
	}

	lastA, lastB := "", ""
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT run_id, member_id, spilled_blob_hashes_json, COALESCE(started_at, 0)
			FROM swarm_members
			WHERE run_id > ? OR (run_id = ? AND member_id > ?)
			ORDER BY run_id ASC, member_id ASC LIMIT 500;`, lastA, lastA, lastB)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query swarm_members: %w", err)
		}
		batch, cerr := collect(rows, func(r *sql.Rows, row *refRow) error {
			var doc string
			if serr := r.Scan(&row.keyA, &row.keyB, &doc, &row.createdAt); serr != nil {
				return serr
			}
			row.refs = []string{doc}
			return nil
		})
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read swarm_members: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerSwarmMember,
				swarmMemberBlobRefOwnerID(r.keyA, r.keyB), r.refs, r.createdAt); err != nil {
				return err
			}
			lastA, lastB = r.keyA, r.keyB
		}
	}

	for _, table := range []struct {
		ownerKind string
		query     string
	}{
		{BlobRefOwnerPromptDraft, `SELECT id, payload_json, created_at FROM prompt_drafts WHERE id > ? ORDER BY id ASC LIMIT 500;`},
		{BlobRefOwnerHandoffCard, `SELECT id, card_json, created_at FROM handoff_cards WHERE id > ? ORDER BY id ASC LIMIT 500;`},
	} {
		lastA = ""
		for {
			rows, err := tx.QueryContext(ctx, table.query, lastA)
			if err != nil {
				return fmt.Errorf("db: v12 backfill query %s: %w", table.ownerKind, err)
			}
			batch, cerr := collect(rows, func(r *sql.Rows, row *refRow) error {
				var doc string
				if serr := r.Scan(&row.keyA, &doc, &row.createdAt); serr != nil {
					return serr
				}
				row.refs = []string{doc}
				return nil
			})
			if cerr != nil {
				return fmt.Errorf("db: v12 backfill read %s: %w", table.ownerKind, cerr)
			}
			if len(batch) == 0 {
				break
			}
			for _, r := range batch {
				if err := insertBlobRefsV12Tx(ctx, tx, table.ownerKind, r.keyA, r.refs, r.createdAt); err != nil {
					return err
				}
				lastA = r.keyA
			}
		}
	}

	lastA = ""
	for {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, title, cue, lesson, evidence_json, proposed_content, target_path,
			       lint_report, critic_notes, adjudication_json, created_at
			FROM knowledge_proposals WHERE id > ? ORDER BY id ASC LIMIT 500;`, lastA)
		if err != nil {
			return fmt.Errorf("db: v12 backfill query knowledge_proposals: %w", err)
		}
		batch, cerr := collect(rows, func(r *sql.Rows, row *refRow) error {
			cols := make([]string, 9)
			ptrs := make([]any, 0, 11)
			ptrs = append(ptrs, &row.keyA)
			for i := range cols {
				ptrs = append(ptrs, &cols[i])
			}
			ptrs = append(ptrs, &row.createdAt)
			if serr := r.Scan(ptrs...); serr != nil {
				return serr
			}
			row.refs = cols
			return nil
		})
		if cerr != nil {
			return fmt.Errorf("db: v12 backfill read knowledge_proposals: %w", cerr)
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if err := insertBlobRefsV12Tx(ctx, tx, BlobRefOwnerKnowledgeProposal, r.keyA, r.refs, r.createdAt); err != nil {
				return err
			}
			lastA = r.keyA
		}
	}
	return nil
}

// applyMigrationV13SessionPin adds the nullable sessions.pinned_at Unix timestamp
// (NULL = unpinned, non-NULL = pinned). Existing rows keep NULL and no other column is touched.
func applyMigrationV13SessionPin(ctx context.Context, tx *sql.Tx) error {
	hasPinned, err := hasTableColumnTx(ctx, tx, "sessions", "pinned_at")
	if err != nil {
		return err
	}
	if hasPinned {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN pinned_at INTEGER;`); err != nil {
		return fmt.Errorf("db: add sessions.pinned_at column: %w", err)
	}
	return nil
}

// applyMigrationV14SwarmReviewRounds adds nullable plan_swarm_review_rounds and
// impl_swarm_review_rounds INTEGER columns to projects and sessions
// (NULL = inherit from parent scope, 0 = disabled, -1 = unlimited, 1..50 = finite cap).
func applyMigrationV14SwarmReviewRounds(ctx context.Context, tx *sql.Tx) error {
	cols := []struct {
		table  string
		column string
	}{
		{"projects", "plan_swarm_review_rounds"},
		{"projects", "impl_swarm_review_rounds"},
		{"sessions", "plan_swarm_review_rounds"},
		{"sessions", "impl_swarm_review_rounds"},
	}
	for _, c := range cols {
		hasCol, err := hasTableColumnTx(ctx, tx, c.table, c.column)
		if err != nil {
			return err
		}
		if hasCol {
			continue
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s INTEGER;`, c.table, c.column)); err != nil {
			return fmt.Errorf("db: add %s.%s column: %w", c.table, c.column, err)
		}
	}
	return nil
}

// SetSessionPinned pins or unpins a session without touching updated_at. Pinning is idempotent:
// a re-pin preserves the original pinned_at timestamp instead of refreshing it.
//
// The pin UPDATE and the 0-row classification SELECT run inside a single serialized writer
// transaction, so a concurrent PATCH {"attention_state":"archived"} / DELETE can neither slip
// between the two statements nor be diagnosed from a stale read, and the archive / side-session
// guard in the UPDATE's WHERE clause keeps an archived+pinned row from ever arising.
func (s *Store) SetSessionPinned(ctx context.Context, sessionID string, pinned bool, nowUnix int64) (retErr error) {
	if !pinned {
		res, err := s.Writer().ExecContext(ctx,
			`UPDATE sessions SET pinned_at = NULL WHERE id = ?;`, sessionID)
		if err != nil {
			return fmt.Errorf("db: set session %s pinned=false: %w", sessionID, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("db: set session %s pinned=false rows affected: %w", sessionID, aerr)
		}
		if affected == 0 {
			return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
		}
		return nil
	}

	tx, err := s.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin set session %s pinned=true: %w", sessionID, err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx,
		`UPDATE sessions SET pinned_at = COALESCE(pinned_at, ?) WHERE id = ? AND attention_state != 'archived' AND COALESCE(source, '') != 'side_session';`,
		nowUnix, sessionID)
	if err != nil {
		return fmt.Errorf("db: set session %s pinned=true: %w", sessionID, err)
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return fmt.Errorf("db: set session %s pinned=true rows affected: %w", sessionID, aerr)
	}
	if affected > 0 {
		if cerr := tx.Commit(); cerr != nil {
			return fmt.Errorf("db: commit set session %s pinned=true: %w", sessionID, cerr)
		}
		return nil
	}

	var attentionState, source string
	qerr := tx.QueryRowContext(ctx,
		`SELECT attention_state, COALESCE(source, '') FROM sessions WHERE id = ?;`, sessionID,
	).Scan(&attentionState, &source)
	if errors.Is(qerr, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	if qerr != nil {
		return fmt.Errorf("db: set session %s pinned=%t: classify rejected pin: %w", sessionID, pinned, qerr)
	}
	if source == "side_session" {
		return fmt.Errorf("%w: %s", ErrSideSessionNotPinnable, sessionID)
	}
	if attentionState == "archived" {
		return fmt.Errorf("%w: %s", ErrSessionArchivedNotPinnable, sessionID)
	}
	return fmt.Errorf("db: set session %s pinned=%t: pin update affected 0 rows (attention_state=%q source=%q)",
		sessionID, pinned, attentionState, source)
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
	ID               string  `json:"id"`
	ProjectID        *string `json:"project_id"`
	SessionID        *string `json:"session_id"`
	SourceKind       string  `json:"source_kind"`
	SourceDedupKey   string  `json:"source_dedup_key"`
	Dimension        string  `json:"dimension"`
	TargetKind       string  `json:"target_kind"`
	TargetPath       string  `json:"target_path"`
	Title            string  `json:"title"`
	Cue              string  `json:"cue"`
	Lesson           string  `json:"lesson"`
	EvidenceJSON     string  `json:"evidence_json"`
	Confidence       string  `json:"confidence"`
	ProposedContent  string  `json:"proposed_content"`
	LintStatus       string  `json:"lint_status"`
	LintReport       string  `json:"lint_report"`
	CriticVerdict    string  `json:"critic_verdict"`
	CriticNotes      string  `json:"critic_notes"`
	Status           string  `json:"status"`
	AppliedRef       *string `json:"applied_ref"`
	CreatedAt        int64   `json:"created_at"`
	ResolvedAt       *int64  `json:"resolved_at"`
	AdjudicatedBy    string  `json:"adjudicated_by"`
	AdjudicatedAt    *int64  `json:"adjudicated_at"`
	AdjudicationJSON string  `json:"adjudication_json"`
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
	status, applied_ref, created_at, resolved_at,
	adjudicated_by, adjudicated_at, adjudication_json
`

func scanKnowledgeProposal(sc proposalRowScanner) (KnowledgeProposal, error) {
	var (
		p             KnowledgeProposal
		projectID     sql.NullString
		sessionID     sql.NullString
		appliedRef    sql.NullString
		resolvedAt    sql.NullInt64
		adjudicatedAt sql.NullInt64
	)
	if err := sc.Scan(
		&p.ID, &projectID, &sessionID, &p.SourceKind, &p.SourceDedupKey,
		&p.Dimension, &p.TargetKind, &p.TargetPath, &p.Title, &p.Cue, &p.Lesson,
		&p.EvidenceJSON, &p.Confidence, &p.ProposedContent,
		&p.LintStatus, &p.LintReport, &p.CriticVerdict, &p.CriticNotes,
		&p.Status, &appliedRef, &p.CreatedAt, &resolvedAt,
		&p.AdjudicatedBy, &adjudicatedAt, &p.AdjudicationJSON,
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
	if adjudicatedAt.Valid {
		v := adjudicatedAt.Int64
		p.AdjudicatedAt = &v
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

	adjudicationJSON := p.AdjudicationJSON
	if strings.TrimSpace(adjudicationJSON) == "" {
		adjudicationJSON = "{}"
	} else if !json.Valid([]byte(adjudicationJSON)) {
		return false, "", fmt.Errorf("%w: invalid adjudication_json", ErrInvalidProposal)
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
			status, applied_ref, created_at, resolved_at,
			adjudicated_by, adjudicated_at, adjudication_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
		p.AdjudicatedBy,
		nullableInt64(p.AdjudicatedAt),
		adjudicationJSON,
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

	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerKnowledgeProposal, proposalID, []string{
		p.Title, p.Cue, p.Lesson, evidenceJSON, p.ProposedContent,
		p.TargetPath, p.LintReport, p.CriticNotes, adjudicationJSON,
	}, createdAt); err != nil {
		return false, "", err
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

// syncKnowledgeProposalBlobRefsTx reloads the blob-bearing text columns of a knowledge_proposals
// row and refreshes its blob_refs ledger rows inside tx. knowledge_proposals has no blob_refs
// write trigger, so every UPDATE of those columns must call this helper.
func syncKnowledgeProposalBlobRefsTx(ctx context.Context, tx *sql.Tx, id string) error {
	var (
		createdAt                                             int64
		title, cue, lesson, evidenceJSON, proposedContent     string
		targetPath, lintReport, criticNotes, adjudicationJSON string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT created_at, title, cue, lesson, evidence_json, proposed_content,
		       target_path, lint_report, critic_notes, adjudication_json
		FROM knowledge_proposals WHERE id = ?;`, id,
	).Scan(&createdAt, &title, &cue, &lesson, &evidenceJSON, &proposedContent,
		&targetPath, &lintReport, &criticNotes, &adjudicationJSON); err != nil {
		return fmt.Errorf("db: reload knowledge_proposal %s for blob refs: %w", id, err)
	}
	return SyncBlobRefsTx(ctx, tx, BlobRefOwnerKnowledgeProposal, id, []string{
		title, cue, lesson, evidenceJSON, proposedContent,
		targetPath, lintReport, criticNotes, adjudicationJSON,
	}, createdAt)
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
	if serr := syncKnowledgeProposalBlobRefsTx(ctx, tx, id); serr != nil {
		return serr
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
	if err := SyncBlobRefsTx(ctx, tx, BlobRefOwnerKnowledgeProposal, updated.ID, []string{
		updated.Title, updated.Cue, updated.Lesson, updated.EvidenceJSON, updated.ProposedContent,
		updated.TargetPath, updated.LintReport, updated.CriticNotes, updated.AdjudicationJSON,
	}, updated.CreatedAt); err != nil {
		return KnowledgeProposal{}, err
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

// UpdateAppSettingJSON performs an atomic read-modify-write of one app_settings key inside a
// single immediate writer transaction (the writer pool opens with _txlock=immediate and
// SetMaxOpenConns(1), so concurrent goroutines never lose an update). mutate receives the stored
// JSON bytes and whether a row exists, and returns the next value plus whether anything changed;
// returning next == nil deletes the key. Unchanged mutations commit without touching the row.
func (s *Store) UpdateAppSettingJSON(
	ctx context.Context,
	key string,
	mutate func(existing []byte, found bool) (next any, changed bool, err error),
) (retErr error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return errors.New("db: empty app_settings key")
	}
	if mutate == nil {
		return errors.New("db: nil app_settings mutate function")
	}
	var nowUnix int64
	if s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpdateAppSettingJSON tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	var existing string
	found := true
	qerr := tx.QueryRowContext(ctx, `SELECT value_json FROM app_settings WHERE key = ?;`, k).Scan(&existing)
	if errors.Is(qerr, sql.ErrNoRows) {
		found = false
	} else if qerr != nil {
		return fmt.Errorf("db: load app_settings %q for update: %w", k, qerr)
	}

	next, changed, merr := mutate([]byte(existing), found)
	if merr != nil {
		return fmt.Errorf("db: mutate app_settings %q: %w", k, merr)
	}
	if changed {
		if next == nil {
			if _, derr := tx.ExecContext(ctx, `DELETE FROM app_settings WHERE key = ?;`, k); derr != nil {
				return fmt.Errorf("db: delete app_settings %q: %w", k, derr)
			}
		} else {
			payload, jerr := json.Marshal(next)
			if jerr != nil {
				return fmt.Errorf("db: marshal app_settings %q: %w", k, jerr)
			}
			if _, uerr := tx.ExecContext(ctx, `
				INSERT INTO app_settings(key, value_json, updated_at)
				VALUES (?, ?, ?)
				ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at;`,
				k, string(payload), nowUnix,
			); uerr != nil {
				return fmt.Errorf("db: save app_settings %q: %w", k, uerr)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpdateAppSettingJSON tx: %w", err)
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

const (
	defaultKnowledgeItemListLimit = 200
	maxKnowledgeItemListLimit     = 1000
	defaultToolCommandListLimit   = 500
	maxToolCommandListLimit       = 5000
	toolCommandChunkSize          = 500
)

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// KnowledgeItem represents a row in the v7 knowledge_items table.
type KnowledgeItem struct {
	ID                 string  `json:"id"`
	Scope              string  `json:"scope"`
	ProjectID          *string `json:"project_id"`
	ItemKind           string  `json:"item_kind"`
	Origin             string  `json:"origin"`
	SourceProposalID   *string `json:"source_proposal_id"`
	StorageRef         string  `json:"storage_ref"`
	ContentSHA256      string  `json:"content_sha256"`
	Title              string  `json:"title"`
	Content            string  `json:"content"`
	CueOrPathsJSON     string  `json:"cue_or_paths_json"`
	AnchorTokensJSON   string  `json:"anchor_tokens_json"`
	Pinned             bool    `json:"pinned"`
	Status             string  `json:"status"`
	CreatedEpoch       int64   `json:"created_epoch"`
	LastInjectedEpoch  int64   `json:"last_injected_epoch"`
	LastHitEpoch       int64   `json:"last_hit_epoch"`
	OpportunityCount   int64   `json:"opportunity_count"`
	LastHitOpportunity int64   `json:"last_hit_opportunity"`
	InjectCount        int64   `json:"inject_count"`
	HitCount           int64   `json:"hit_count"`
	HelpfulCount       int64   `json:"helpful_count"`
	HarmfulCount       int64   `json:"harmful_count"`
	ArchiveReason      string  `json:"archive_reason"`
	CreatedAt          int64   `json:"created_at"`
	UpdatedAt          int64   `json:"updated_at"`
	ArchivedAt         *int64  `json:"archived_at"`
}

// ToolMacro represents a row in the v7 tool_macros table.
type ToolMacro struct {
	ID                string  `json:"id"`
	Scope             string  `json:"scope"`
	ProjectID         *string `json:"project_id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	Runner            string  `json:"runner"`
	ReadOnly          bool    `json:"read_only"`
	ParamsSchemaJSON  string  `json:"params_schema_json"`
	StepsJSON         string  `json:"steps_json"`
	FingerprintSHA256 string  `json:"fingerprint_sha256"`
	Status            string  `json:"status"`
	Pinned            bool    `json:"pinned"`
	CreatedEpoch      int64   `json:"created_epoch"`
	LastUsedEpoch     int64   `json:"last_used_epoch"`
	RunCount          int64   `json:"run_count"`
	SuccessCount      int64   `json:"success_count"`
	FailCount         int64   `json:"fail_count"`
	CreatedAt         int64   `json:"created_at"`
	UpdatedAt         int64   `json:"updated_at"`
}

// ToolCommandLogEntry represents a row in the v7 tool_command_log table.
type ToolCommandLogEntry struct {
	ID           int64   `json:"id"`
	SessionID    string  `json:"session_id"`
	ProjectID    *string `json:"project_id"`
	TurnSeq      int     `json:"turn_seq"`
	Runner       string  `json:"runner"`
	CommandText  string  `json:"command_text"`
	StructuralFP string  `json:"structural_fp"`
	IsError      bool    `json:"is_error"`
	MinedAt      *int64  `json:"mined_at"`
	CreatedAt    int64   `json:"created_at"`
}

func isValidKnowledgeItemKind(v string) bool {
	switch v {
	case "always_on_fact", "path_gated_fact", "always_on_rule", "path_gated_rule", "skill", "tool_macro":
		return true
	default:
		return false
	}
}

func isValidKnowledgeItemOrigin(v string) bool {
	switch v {
	case "manual", "config", "human_approved", "auto_adjudicated", "auto_macro":
		return true
	default:
		return false
	}
}

func isValidKnowledgeItemStatus(v string) bool {
	return v == "active" || v == "archived"
}

func isValidToolRunner(v string) bool {
	return v == "shell" || v == "exec"
}

func isValidToolMacroStatus(v string) bool {
	return v == "active" || v == "archived"
}

// AdvanceActivityEpoch atomically increments the activity epoch for scope by delta
// (creating the row at epoch = delta if missing) and returns the new epoch.
func (s *Store) AdvanceActivityEpoch(ctx context.Context, scope string, delta int64, nowUnix int64) (epoch int64, retErr error) {
	sc := strings.TrimSpace(scope)
	if sc == "" {
		return 0, errors.New("db: empty activity epoch scope")
	}
	if delta < 0 {
		return 0, fmt.Errorf("db: negative activity epoch delta %d", delta)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("db: begin AdvanceActivityEpoch tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO activity_epochs(scope, epoch, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(scope) DO UPDATE SET
			epoch = activity_epochs.epoch + excluded.epoch,
			updated_at = excluded.updated_at;`,
		sc, delta, nowUnix,
	); err != nil {
		return 0, fmt.Errorf("db: advance activity_epochs %q: %w", sc, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT epoch FROM activity_epochs WHERE scope = ?;`, sc).Scan(&epoch); err != nil {
		return 0, fmt.Errorf("db: read advanced activity_epochs %q: %w", sc, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("db: commit AdvanceActivityEpoch tx: %w", err)
	}
	return epoch, nil
}

// GetActivityEpoch returns the current activity epoch for scope from the read-only pool,
// or 0 if no row exists yet.
func (s *Store) GetActivityEpoch(ctx context.Context, scope string) (int64, error) {
	sc := strings.TrimSpace(scope)
	if sc == "" {
		return 0, errors.New("db: empty activity epoch scope")
	}
	var epoch int64
	err := s.reader.QueryRowContext(ctx, `SELECT epoch FROM activity_epochs WHERE scope = ?;`, sc).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("db: get activity_epochs %q: %w", sc, err)
	}
	return epoch, nil
}

// RecordProposalAdjudication validates status and criticVerdict and performs an atomic
// CAS update on a pending knowledge_proposals row.
func (s *Store) RecordProposalAdjudication(ctx context.Context, id, status, criticVerdict, adjudicatedBy, adjudicationJSON string, adjudicatedAt int64) (retErr error) {
	propID := strings.TrimSpace(id)
	if propID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidProposal)
	}
	if !isValidProposalStatus(status) {
		return fmt.Errorf("%w: invalid status %q", ErrInvalidProposal, status)
	}
	if !isValidProposalCriticVerdict(criticVerdict) {
		return fmt.Errorf("%w: invalid critic_verdict %q", ErrInvalidProposal, criticVerdict)
	}
	adjJSON := adjudicationJSON
	if strings.TrimSpace(adjJSON) == "" {
		adjJSON = "{}"
	} else if !json.Valid([]byte(adjJSON)) {
		return fmt.Errorf("%w: invalid adjudication_json", ErrInvalidProposal)
	}
	if adjudicatedAt == 0 && s.clock != nil {
		adjudicatedAt = s.clock.Now().Unix()
	}

	var resolvedAt sql.NullInt64
	if status != "pending" {
		resolvedAt = sql.NullInt64{Int64: adjudicatedAt, Valid: true}
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RecordProposalAdjudication tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_proposals
		SET status = ?,
		    critic_verdict = ?,
		    adjudicated_by = ?,
		    adjudicated_at = ?,
		    adjudication_json = ?,
		    resolved_at = ?
		WHERE id = ? AND status = 'pending';`,
		status, criticVerdict, adjudicatedBy, adjudicatedAt, adjJSON, resolvedAt, propID,
	)
	if err != nil {
		return fmt.Errorf("db: record proposal adjudication %s: %w", propID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: record proposal adjudication rows affected: %w", err)
	}
	if n == 0 {
		var currentStatus string
		qerr := tx.QueryRowContext(ctx, `SELECT status FROM knowledge_proposals WHERE id = ?;`, propID).Scan(&currentStatus)
		if errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrProposalNotFound, propID)
		}
		if qerr != nil {
			return fmt.Errorf("db: inspect knowledge_proposal status %s: %w", propID, qerr)
		}
		return fmt.Errorf("%w: status=%s expected=pending", ErrProposalAlreadyResolved, currentStatus)
	}
	if serr := syncKnowledgeProposalBlobRefsTx(ctx, tx, propID); serr != nil {
		return serr
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RecordProposalAdjudication tx: %w", err)
	}
	return nil
}

// ListUnadjudicatedProposals returns pending knowledge proposals that have never been
// adjudicated (adjudicated_at IS NULL) or were deferred due to a dirty worktree with
// critic_verdict = 'pass' and retry_after_unix <= nowUnix.
func (s *Store) ListUnadjudicatedProposals(ctx context.Context, projectID string, limit int, nowUnix int64) ([]KnowledgeProposal, error) {
	return s.ListUnadjudicatedProposalsWithOptions(ctx, projectID, limit, nowUnix, false)
}

// ListUnadjudicatedProposalsWithOptions extends ListUnadjudicatedProposals. When
// includeDeferredHuman is true it additionally returns pending proposals previously
// adjudicated with adjudication_json outcome = 'defer_human' so full-autonomous
// consolidation can re-adjudicate them.
func (s *Store) ListUnadjudicatedProposalsWithOptions(ctx context.Context, projectID string, limit int, nowUnix int64, includeDeferredHuman bool) ([]KnowledgeProposal, error) {
	if limit <= 0 {
		limit = defaultProposalListLimit
	} else if limit > maxProposalListLimit {
		limit = maxProposalListLimit
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	where := `
		status = 'pending'
		AND (
			adjudicated_at IS NULL
			OR (
				critic_verdict = 'pass'
				AND CASE WHEN json_valid(adjudication_json) THEN json_extract(adjudication_json, '$.outcome') END = 'defer_dirty_worktree'
				AND CASE WHEN json_valid(adjudication_json) THEN json_type(adjudication_json, '$.retry_after_unix') END IN ('integer', 'real')
				AND CASE WHEN json_valid(adjudication_json) THEN json_extract(adjudication_json, '$.retry_after_unix') END <= ?
			)`
	if includeDeferredHuman {
		where += `
			OR CASE WHEN json_valid(adjudication_json) THEN json_extract(adjudication_json, '$.outcome') END = 'defer_human'`
	}
	where += `
		)`

	proj := strings.TrimSpace(projectID)
	var (
		rows *sql.Rows
		err  error
	)
	if proj == "" {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+knowledgeProposalSelectColumns+`
			 FROM knowledge_proposals
			 WHERE `+where+`
			 ORDER BY created_at ASC, id ASC
			 LIMIT ?;`,
			nowUnix, limit,
		)
	} else {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+knowledgeProposalSelectColumns+`
			 FROM knowledge_proposals
			 WHERE project_id = ? AND `+where+`
			 ORDER BY created_at ASC, id ASC
			 LIMIT ?;`,
			proj, nowUnix, limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("db: list unadjudicated knowledge_proposals: %w", err)
	}

	out := make([]KnowledgeProposal, 0)
	for rows.Next() {
		p, serr := scanKnowledgeProposal(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan unadjudicated knowledge_proposals: %w", serr), cerr)
		}
		out = append(out, p)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate unadjudicated knowledge_proposals: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close unadjudicated knowledge_proposals rows: %w", cerr)
	}
	return out, nil
}

const knowledgeItemSelectColumns = `
	id, scope, project_id, item_kind, origin, source_proposal_id,
	storage_ref, content_sha256, title, content, cue_or_paths_json,
	anchor_tokens_json, pinned, status, created_epoch, last_injected_epoch,
	last_hit_epoch, opportunity_count, last_hit_opportunity, inject_count,
	hit_count, helpful_count, harmful_count, archive_reason,
	created_at, updated_at, archived_at
`

func scanKnowledgeItem(sc proposalRowScanner) (KnowledgeItem, error) {
	var (
		item             KnowledgeItem
		projectID        sql.NullString
		sourceProposalID sql.NullString
		pinnedInt        int
		archivedAt       sql.NullInt64
	)
	if err := sc.Scan(
		&item.ID, &item.Scope, &projectID, &item.ItemKind, &item.Origin, &sourceProposalID,
		&item.StorageRef, &item.ContentSHA256, &item.Title, &item.Content, &item.CueOrPathsJSON,
		&item.AnchorTokensJSON, &pinnedInt, &item.Status, &item.CreatedEpoch, &item.LastInjectedEpoch,
		&item.LastHitEpoch, &item.OpportunityCount, &item.LastHitOpportunity, &item.InjectCount,
		&item.HitCount, &item.HelpfulCount, &item.HarmfulCount, &item.ArchiveReason,
		&item.CreatedAt, &item.UpdatedAt, &archivedAt,
	); err != nil {
		return KnowledgeItem{}, err
	}
	item.Pinned = pinnedInt != 0
	if projectID.Valid {
		v := projectID.String
		item.ProjectID = &v
	}
	if sourceProposalID.Valid {
		v := sourceProposalID.String
		item.SourceProposalID = &v
	}
	if archivedAt.Valid {
		v := archivedAt.Int64
		item.ArchivedAt = &v
	}
	return item, nil
}

// UpsertKnowledgeItem validates and inserts or updates a knowledge_items row atomically.
func (s *Store) UpsertKnowledgeItem(ctx context.Context, item KnowledgeItem) (retErr error) {
	id := strings.TrimSpace(item.ID)
	if id == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidKnowledgeItem)
	}
	scope := strings.TrimSpace(item.Scope)
	if scope == "" {
		return fmt.Errorf("%w: empty scope", ErrInvalidKnowledgeItem)
	}
	if !isValidKnowledgeItemKind(item.ItemKind) {
		return fmt.Errorf("%w: invalid item_kind %q", ErrInvalidKnowledgeItem, item.ItemKind)
	}
	if !isValidKnowledgeItemOrigin(item.Origin) {
		return fmt.Errorf("%w: invalid origin %q", ErrInvalidKnowledgeItem, item.Origin)
	}
	if strings.TrimSpace(item.ContentSHA256) == "" {
		return fmt.Errorf("%w: empty content_sha256", ErrInvalidKnowledgeItem)
	}
	status := item.Status
	if status == "" {
		status = "active"
	}
	if !isValidKnowledgeItemStatus(status) {
		return fmt.Errorf("%w: invalid status %q", ErrInvalidKnowledgeItem, status)
	}
	cueOrPathsJSON := item.CueOrPathsJSON
	if strings.TrimSpace(cueOrPathsJSON) == "" {
		cueOrPathsJSON = "[]"
	} else if !json.Valid([]byte(cueOrPathsJSON)) {
		return fmt.Errorf("%w: invalid cue_or_paths_json", ErrInvalidKnowledgeItem)
	}
	anchorTokensJSON := item.AnchorTokensJSON
	if strings.TrimSpace(anchorTokensJSON) == "" {
		anchorTokensJSON = "[]"
	} else if !json.Valid([]byte(anchorTokensJSON)) {
		return fmt.Errorf("%w: invalid anchor_tokens_json", ErrInvalidKnowledgeItem)
	}

	var nowUnix int64
	if s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}
	createdAt := item.CreatedAt
	if createdAt == 0 {
		createdAt = nowUnix
	}
	updatedAt := item.UpdatedAt
	if updatedAt == 0 {
		updatedAt = createdAt
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpsertKnowledgeItem tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO knowledge_items (
			id, scope, project_id, item_kind, origin, source_proposal_id,
			storage_ref, content_sha256, title, content, cue_or_paths_json,
			anchor_tokens_json, pinned, status, created_epoch, last_injected_epoch,
			last_hit_epoch, opportunity_count, last_hit_opportunity, inject_count,
			hit_count, helpful_count, harmful_count, archive_reason,
			created_at, updated_at, archived_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			scope = excluded.scope,
			project_id = excluded.project_id,
			item_kind = excluded.item_kind,
			origin = excluded.origin,
			source_proposal_id = excluded.source_proposal_id,
			storage_ref = excluded.storage_ref,
			content_sha256 = excluded.content_sha256,
			title = excluded.title,
			content = excluded.content,
			cue_or_paths_json = excluded.cue_or_paths_json,
			anchor_tokens_json = excluded.anchor_tokens_json,
			pinned = excluded.pinned,
			status = excluded.status,
			created_epoch = CASE WHEN knowledge_items.created_epoch > 0 THEN knowledge_items.created_epoch ELSE excluded.created_epoch END,
			last_injected_epoch = MAX(knowledge_items.last_injected_epoch, excluded.last_injected_epoch),
			last_hit_epoch = MAX(knowledge_items.last_hit_epoch, excluded.last_hit_epoch),
			opportunity_count = MAX(knowledge_items.opportunity_count, excluded.opportunity_count),
			last_hit_opportunity = MAX(knowledge_items.last_hit_opportunity, excluded.last_hit_opportunity),
			inject_count = MAX(knowledge_items.inject_count, excluded.inject_count),
			hit_count = MAX(knowledge_items.hit_count, excluded.hit_count),
			helpful_count = MAX(knowledge_items.helpful_count, excluded.helpful_count),
			harmful_count = MAX(knowledge_items.harmful_count, excluded.harmful_count),
			archive_reason = excluded.archive_reason,
			updated_at = excluded.updated_at,
			archived_at = excluded.archived_at;`,
		id, scope, nullableTrimmedString(item.ProjectID), item.ItemKind, item.Origin,
		nullableTrimmedString(item.SourceProposalID), item.StorageRef, item.ContentSHA256,
		item.Title, item.Content, cueOrPathsJSON, anchorTokensJSON,
		boolToInt(item.Pinned), status, item.CreatedEpoch, item.LastInjectedEpoch,
		item.LastHitEpoch, item.OpportunityCount, item.LastHitOpportunity, item.InjectCount,
		item.HitCount, item.HelpfulCount, item.HarmfulCount, item.ArchiveReason,
		createdAt, updatedAt, nullableInt64(item.ArchivedAt),
	); err != nil {
		return fmt.Errorf("db: upsert knowledge_item %s: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpsertKnowledgeItem tx: %w", err)
	}
	return nil
}

// GetKnowledgeItem fetches a single knowledge_items row by ID from the read-only pool.
func (s *Store) GetKnowledgeItem(ctx context.Context, id string) (KnowledgeItem, error) {
	row := s.reader.QueryRowContext(ctx,
		`SELECT `+knowledgeItemSelectColumns+` FROM knowledge_items WHERE id = ?;`,
		id,
	)
	item, err := scanKnowledgeItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return KnowledgeItem{}, fmt.Errorf("%w: %s", ErrKnowledgeItemNotFound, id)
	}
	if err != nil {
		return KnowledgeItem{}, fmt.Errorf("db: get knowledge_item %s: %w", id, err)
	}
	return item, nil
}

// ListKnowledgeItems lists knowledge_items from the read-only pool, optionally filtered by scope and status.
func (s *Store) ListKnowledgeItems(ctx context.Context, scope, status string, limit int) ([]KnowledgeItem, error) {
	sc := strings.TrimSpace(scope)
	st := strings.TrimSpace(status)
	if st != "" && !isValidKnowledgeItemStatus(st) {
		return nil, fmt.Errorf("%w: invalid status filter %q", ErrInvalidKnowledgeItem, st)
	}
	if limit <= 0 {
		limit = defaultKnowledgeItemListLimit
	} else if limit > maxKnowledgeItemListLimit {
		limit = maxKnowledgeItemListLimit
	}

	var (
		clauses []string
		args    []any
	)
	if sc != "" {
		clauses = append(clauses, "scope = ?")
		args = append(args, sc)
	}
	if st != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, st)
	}
	query := `SELECT ` + knowledgeItemSelectColumns + ` FROM knowledge_items`
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY pinned DESC, updated_at DESC, id ASC LIMIT ?;`
	args = append(args, limit)

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list knowledge_items: %w", err)
	}

	out := make([]KnowledgeItem, 0)
	for rows.Next() {
		item, serr := scanKnowledgeItem(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan knowledge_items: %w", serr), cerr)
		}
		out = append(out, item)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate knowledge_items: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close knowledge_items rows: %w", cerr)
	}
	return out, nil
}

// RecordKnowledgeItemUsage atomically increments usage counters and updates epoch/opportunity
// high-water marks on a knowledge_items row.
func (s *Store) RecordKnowledgeItemUsage(ctx context.Context, id string, curEpoch int64, injected, opportunity, hit, helpful, harmful bool, nowUnix int64) (retErr error) {
	itemID := strings.TrimSpace(id)
	if itemID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidKnowledgeItem)
	}
	if curEpoch < 0 {
		return fmt.Errorf("%w: negative curEpoch %d", ErrInvalidKnowledgeItem, curEpoch)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	injInc := boolToInt(injected)
	oppInc := boolToInt(opportunity)
	hitInc := boolToInt(hit)
	helpInc := boolToInt(helpful)
	harmInc := boolToInt(harmful)

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RecordKnowledgeItemUsage tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_items
		SET inject_count = inject_count + ?,
		    opportunity_count = opportunity_count + ?,
		    hit_count = hit_count + ?,
		    helpful_count = helpful_count + ?,
		    harmful_count = harmful_count + ?,
		    last_injected_epoch = CASE WHEN ? = 1 THEN MAX(last_injected_epoch, ?) ELSE last_injected_epoch END,
		    last_hit_epoch = CASE WHEN ? = 1 THEN MAX(last_hit_epoch, ?) ELSE last_hit_epoch END,
		    last_hit_opportunity = CASE WHEN ? = 1 THEN (opportunity_count + ?) ELSE last_hit_opportunity END,
		    updated_at = ?
		WHERE id = ?;`,
		injInc, oppInc, hitInc, helpInc, harmInc,
		injInc, curEpoch,
		hitInc, curEpoch,
		hitInc, oppInc,
		nowUnix, itemID,
	)
	if err != nil {
		return fmt.Errorf("db: record knowledge_item usage %s: %w", itemID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: record knowledge_item usage rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrKnowledgeItemNotFound, itemID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RecordKnowledgeItemUsage tx: %w", err)
	}
	return nil
}

// SetKnowledgeItemPinned updates the pinned flag on a knowledge_items row.
func (s *Store) SetKnowledgeItemPinned(ctx context.Context, id string, pinned bool, nowUnix int64) (retErr error) {
	itemID := strings.TrimSpace(id)
	if itemID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidKnowledgeItem)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin SetKnowledgeItemPinned tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_items
		SET pinned = ?, updated_at = ?
		WHERE id = ?;`,
		boolToInt(pinned), nowUnix, itemID,
	)
	if err != nil {
		return fmt.Errorf("db: set knowledge_item pinned %s: %w", itemID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: set knowledge_item pinned rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrKnowledgeItemNotFound, itemID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit SetKnowledgeItemPinned tx: %w", err)
	}
	return nil
}

// ArchiveKnowledgeItem transitions a knowledge_items row to archived with reason and archived_at.
func (s *Store) ArchiveKnowledgeItem(ctx context.Context, id, reason string, nowUnix int64) (retErr error) {
	itemID := strings.TrimSpace(id)
	if itemID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidKnowledgeItem)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin ArchiveKnowledgeItem tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_items
		SET status = 'archived',
		    archive_reason = ?,
		    archived_at = ?,
		    updated_at = ?
		WHERE id = ?;`,
		reason, nowUnix, nowUnix, itemID,
	)
	if err != nil {
		return fmt.Errorf("db: archive knowledge_item %s: %w", itemID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: archive knowledge_item rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrKnowledgeItemNotFound, itemID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit ArchiveKnowledgeItem tx: %w", err)
	}
	return nil
}

// RestoreKnowledgeItem restores an archived knowledge_items row to active and refreshes
// its activity baseline at curEpoch so it receives a fresh grace window.
func (s *Store) RestoreKnowledgeItem(ctx context.Context, id string, curEpoch int64, nowUnix int64) (retErr error) {
	itemID := strings.TrimSpace(id)
	if itemID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidKnowledgeItem)
	}
	if curEpoch < 0 {
		return fmt.Errorf("%w: negative curEpoch %d", ErrInvalidKnowledgeItem, curEpoch)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RestoreKnowledgeItem tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE knowledge_items
		SET status = 'active',
		    archive_reason = '',
		    archived_at = NULL,
		    last_hit_epoch = MAX(last_hit_epoch, ?),
		    last_hit_opportunity = opportunity_count,
		    harmful_count = 0,
		    updated_at = ?
		WHERE id = ?;`,
		curEpoch, nowUnix, itemID,
	)
	if err != nil {
		return fmt.Errorf("db: restore knowledge_item %s: %w", itemID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: restore knowledge_item rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrKnowledgeItemNotFound, itemID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RestoreKnowledgeItem tx: %w", err)
	}
	return nil
}

// ListStaleKnowledgeItems returns active, unpinned auto-origin knowledge items that are either
// idle past idleEpochs (opportunity-based for path-gated items, epoch-based for non-path-gated items)
// or net-harmful (harmful_count >= 3 AND harmful_count > helpful_count).
func (s *Store) ListStaleKnowledgeItems(ctx context.Context, scope string, curEpoch int64, idleEpochs int) ([]KnowledgeItem, error) {
	if curEpoch < 0 {
		return nil, fmt.Errorf("%w: negative curEpoch %d", ErrInvalidKnowledgeItem, curEpoch)
	}
	const staleWhere = `
		status = 'active'
		AND pinned = 0
		AND origin IN ('auto_adjudicated', 'auto_macro')
		AND (
			(harmful_count >= 3 AND harmful_count > helpful_count)
			OR (
				? > 0
				AND (
					(item_kind IN ('path_gated_rule', 'path_gated_fact') AND (opportunity_count - last_hit_opportunity) >= ?)
					OR (
						item_kind IN ('always_on_fact', 'tool_macro', 'always_on_rule', 'skill')
						AND (? - CASE WHEN created_epoch >= last_hit_epoch THEN created_epoch ELSE last_hit_epoch END) >= ?
					)
				)
			)
		)`

	sc := strings.TrimSpace(scope)
	var (
		rows *sql.Rows
		err  error
	)
	if sc == "" {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+knowledgeItemSelectColumns+`
			 FROM knowledge_items
			 WHERE `+staleWhere+`
			 ORDER BY updated_at ASC, id ASC;`,
			idleEpochs, idleEpochs, curEpoch, idleEpochs,
		)
	} else {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+knowledgeItemSelectColumns+`
			 FROM knowledge_items
			 WHERE scope = ? AND `+staleWhere+`
			 ORDER BY updated_at ASC, id ASC;`,
			sc, idleEpochs, idleEpochs, curEpoch, idleEpochs,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("db: list stale knowledge_items: %w", err)
	}

	out := make([]KnowledgeItem, 0)
	for rows.Next() {
		item, serr := scanKnowledgeItem(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan stale knowledge_items: %w", serr), cerr)
		}
		out = append(out, item)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate stale knowledge_items: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close stale knowledge_items rows: %w", cerr)
	}
	return out, nil
}

// PurgeExpiredArchivedKnowledgeItems hard-deletes unpinned archived knowledge_items whose
// elapsed activity epochs since last activity reach or exceed hardGCEpochs.
func (s *Store) PurgeExpiredArchivedKnowledgeItems(ctx context.Context, scope string, curEpoch int64, hardGCEpochs int) (deleted int64, retErr error) {
	if curEpoch < 0 {
		return 0, fmt.Errorf("%w: negative curEpoch %d", ErrInvalidKnowledgeItem, curEpoch)
	}
	if hardGCEpochs <= 0 {
		return 0, nil
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("db: begin PurgeExpiredArchivedKnowledgeItems tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	const gcWhere = `
		status = 'archived'
		AND pinned = 0
		AND (? - MAX(created_epoch, last_injected_epoch, last_hit_epoch)) >= ?`

	sc := strings.TrimSpace(scope)
	var res sql.Result
	if sc == "" {
		res, err = tx.ExecContext(ctx, `DELETE FROM knowledge_items WHERE `+gcWhere+`;`, curEpoch, hardGCEpochs)
	} else {
		res, err = tx.ExecContext(ctx, `DELETE FROM knowledge_items WHERE scope = ? AND `+gcWhere+`;`, sc, curEpoch, hardGCEpochs)
	}
	if err != nil {
		return 0, fmt.Errorf("db: purge expired archived knowledge_items: %w", err)
	}
	deleted, err = res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("db: purge expired archived knowledge_items rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("db: commit PurgeExpiredArchivedKnowledgeItems tx: %w", err)
	}
	return deleted, nil
}

const toolMacroSelectColumns = `
	id, scope, project_id, name, description, runner, read_only,
	params_schema_json, steps_json, fingerprint_sha256, status, pinned,
	created_epoch, last_used_epoch, run_count, success_count, fail_count,
	created_at, updated_at
`

func scanToolMacro(sc proposalRowScanner) (ToolMacro, error) {
	var (
		m           ToolMacro
		projectID   sql.NullString
		readOnlyInt int
		pinnedInt   int
	)
	if err := sc.Scan(
		&m.ID, &m.Scope, &projectID, &m.Name, &m.Description, &m.Runner, &readOnlyInt,
		&m.ParamsSchemaJSON, &m.StepsJSON, &m.FingerprintSHA256, &m.Status, &pinnedInt,
		&m.CreatedEpoch, &m.LastUsedEpoch, &m.RunCount, &m.SuccessCount, &m.FailCount,
		&m.CreatedAt, &m.UpdatedAt,
	); err != nil {
		return ToolMacro{}, err
	}
	m.ReadOnly = readOnlyInt != 0
	m.Pinned = pinnedInt != 0
	if projectID.Valid {
		v := projectID.String
		m.ProjectID = &v
	}
	return m, nil
}

// UpsertToolMacro validates and inserts or updates a tool_macros row atomically
// (upserting on either primary key id or unique (scope, name)).
func (s *Store) UpsertToolMacro(ctx context.Context, m ToolMacro) (retErr error) {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidToolMacro)
	}
	scope := strings.TrimSpace(m.Scope)
	if scope == "" {
		return fmt.Errorf("%w: empty scope", ErrInvalidToolMacro)
	}
	name := strings.TrimSpace(m.Name)
	if name == "" {
		return fmt.Errorf("%w: empty name", ErrInvalidToolMacro)
	}
	if !isValidToolRunner(m.Runner) {
		return fmt.Errorf("%w: invalid runner %q", ErrInvalidToolMacro, m.Runner)
	}
	paramsSchemaJSON := m.ParamsSchemaJSON
	if strings.TrimSpace(paramsSchemaJSON) == "" {
		paramsSchemaJSON = "[]"
	} else if !json.Valid([]byte(paramsSchemaJSON)) {
		return fmt.Errorf("%w: invalid params_schema_json", ErrInvalidToolMacro)
	}
	stepsJSON := m.StepsJSON
	if strings.TrimSpace(stepsJSON) == "" || !json.Valid([]byte(stepsJSON)) {
		return fmt.Errorf("%w: invalid steps_json", ErrInvalidToolMacro)
	}
	if strings.TrimSpace(m.FingerprintSHA256) == "" {
		return fmt.Errorf("%w: empty fingerprint_sha256", ErrInvalidToolMacro)
	}
	status := m.Status
	if status == "" {
		status = "active"
	}
	if !isValidToolMacroStatus(status) {
		return fmt.Errorf("%w: invalid status %q", ErrInvalidToolMacro, status)
	}

	var nowUnix int64
	if s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}
	createdAt := m.CreatedAt
	if createdAt == 0 {
		createdAt = nowUnix
	}
	updatedAt := m.UpdatedAt
	if updatedAt == 0 {
		updatedAt = createdAt
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin UpsertToolMacro tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tool_macros (
			id, scope, project_id, name, description, runner, read_only,
			params_schema_json, steps_json, fingerprint_sha256, status, pinned,
			created_epoch, last_used_epoch, run_count, success_count, fail_count,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			scope = excluded.scope,
			project_id = excluded.project_id,
			name = excluded.name,
			description = excluded.description,
			runner = excluded.runner,
			read_only = excluded.read_only,
			params_schema_json = excluded.params_schema_json,
			steps_json = excluded.steps_json,
			fingerprint_sha256 = excluded.fingerprint_sha256,
			status = excluded.status,
			pinned = excluded.pinned,
			created_epoch = CASE WHEN tool_macros.created_epoch > 0 THEN tool_macros.created_epoch ELSE excluded.created_epoch END,
			last_used_epoch = MAX(tool_macros.last_used_epoch, excluded.last_used_epoch),
			run_count = MAX(tool_macros.run_count, excluded.run_count),
			success_count = MAX(tool_macros.success_count, excluded.success_count),
			fail_count = MAX(tool_macros.fail_count, excluded.fail_count),
			updated_at = excluded.updated_at
		ON CONFLICT(scope, name) DO UPDATE SET
			project_id = excluded.project_id,
			description = excluded.description,
			runner = excluded.runner,
			read_only = excluded.read_only,
			params_schema_json = excluded.params_schema_json,
			steps_json = excluded.steps_json,
			fingerprint_sha256 = excluded.fingerprint_sha256,
			status = excluded.status,
			pinned = excluded.pinned,
			created_epoch = CASE WHEN tool_macros.created_epoch > 0 THEN tool_macros.created_epoch ELSE excluded.created_epoch END,
			last_used_epoch = MAX(tool_macros.last_used_epoch, excluded.last_used_epoch),
			run_count = MAX(tool_macros.run_count, excluded.run_count),
			success_count = MAX(tool_macros.success_count, excluded.success_count),
			fail_count = MAX(tool_macros.fail_count, excluded.fail_count),
			updated_at = excluded.updated_at;`,
		id, scope, nullableTrimmedString(m.ProjectID), name, m.Description, m.Runner,
		boolToInt(m.ReadOnly), paramsSchemaJSON, stepsJSON, m.FingerprintSHA256,
		status, boolToInt(m.Pinned), m.CreatedEpoch, m.LastUsedEpoch,
		m.RunCount, m.SuccessCount, m.FailCount, createdAt, updatedAt,
	); err != nil {
		return fmt.Errorf("db: upsert tool_macro %s (%s/%s): %w", id, scope, name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit UpsertToolMacro tx: %w", err)
	}
	return nil
}

// GetToolMacroByName fetches a tool_macros row by (scope, name) from the read-only pool.
func (s *Store) GetToolMacroByName(ctx context.Context, scope, name string) (ToolMacro, error) {
	row := s.reader.QueryRowContext(ctx,
		`SELECT `+toolMacroSelectColumns+` FROM tool_macros WHERE scope = ? AND name = ?;`,
		strings.TrimSpace(scope), strings.TrimSpace(name),
	)
	m, err := scanToolMacro(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ToolMacro{}, fmt.Errorf("%w: %s/%s", ErrToolMacroNotFound, scope, name)
	}
	if err != nil {
		return ToolMacro{}, fmt.Errorf("db: get tool_macro by name %s/%s: %w", scope, name, err)
	}
	return m, nil
}

// GetToolMacroByID fetches a tool_macros row by ID from the read-only pool.
func (s *Store) GetToolMacroByID(ctx context.Context, id string) (ToolMacro, error) {
	row := s.reader.QueryRowContext(ctx,
		`SELECT `+toolMacroSelectColumns+` FROM tool_macros WHERE id = ?;`,
		id,
	)
	m, err := scanToolMacro(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ToolMacro{}, fmt.Errorf("%w: %s", ErrToolMacroNotFound, id)
	}
	if err != nil {
		return ToolMacro{}, fmt.Errorf("db: get tool_macro by id %s: %w", id, err)
	}
	return m, nil
}

// ListToolMacros lists tool_macros from the read-only pool, optionally filtered by scope and status.
func (s *Store) ListToolMacros(ctx context.Context, scope, status string) ([]ToolMacro, error) {
	sc := strings.TrimSpace(scope)
	st := strings.TrimSpace(status)
	if st != "" && !isValidToolMacroStatus(st) {
		return nil, fmt.Errorf("%w: invalid status filter %q", ErrInvalidToolMacro, st)
	}

	var (
		clauses []string
		args    []any
	)
	if sc != "" {
		clauses = append(clauses, "scope = ?")
		args = append(args, sc)
	}
	if st != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, st)
	}
	query := `SELECT ` + toolMacroSelectColumns + ` FROM tool_macros`
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY pinned DESC, name ASC, id ASC;`

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list tool_macros: %w", err)
	}

	out := make([]ToolMacro, 0)
	for rows.Next() {
		m, serr := scanToolMacro(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan tool_macros: %w", serr), cerr)
		}
		out = append(out, m)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate tool_macros: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close tool_macros rows: %w", cerr)
	}
	return out, nil
}

// RecordToolMacroRun atomically increments execution counters and updates last_used_epoch on a tool_macros row.
func (s *Store) RecordToolMacroRun(ctx context.Context, id string, curEpoch int64, succeeded bool, nowUnix int64) (retErr error) {
	macroID := strings.TrimSpace(id)
	if macroID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidToolMacro)
	}
	if curEpoch < 0 {
		return fmt.Errorf("%w: negative curEpoch %d", ErrInvalidToolMacro, curEpoch)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin RecordToolMacroRun tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE tool_macros
		SET run_count = run_count + 1,
		    success_count = success_count + ?,
		    fail_count = fail_count + ?,
		    last_used_epoch = MAX(last_used_epoch, ?),
		    updated_at = ?
		WHERE id = ?;`,
		boolToInt(succeeded), boolToInt(!succeeded), curEpoch, nowUnix, macroID,
	)
	if err != nil {
		return fmt.Errorf("db: record tool_macro run %s: %w", macroID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: record tool_macro run rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrToolMacroNotFound, macroID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit RecordToolMacroRun tx: %w", err)
	}
	return nil
}

// SetToolMacroPinned updates the pinned flag on a tool_macros row.
func (s *Store) SetToolMacroPinned(ctx context.Context, id string, pinned bool, nowUnix int64) (retErr error) {
	macroID := strings.TrimSpace(id)
	if macroID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidToolMacro)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin SetToolMacroPinned tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE tool_macros
		SET pinned = ?, updated_at = ?
		WHERE id = ?;`,
		boolToInt(pinned), nowUnix, macroID,
	)
	if err != nil {
		return fmt.Errorf("db: set tool_macro pinned %s: %w", macroID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: set tool_macro pinned rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrToolMacroNotFound, macroID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit SetToolMacroPinned tx: %w", err)
	}
	return nil
}

// SetToolMacroStatus updates status ('active' or 'archived') on a tool_macros row, refreshing
// last_used_epoch to curEpoch when restoring to 'active'.
func (s *Store) SetToolMacroStatus(ctx context.Context, id, status string, curEpoch int64, nowUnix int64) (retErr error) {
	macroID := strings.TrimSpace(id)
	if macroID == "" {
		return fmt.Errorf("%w: empty id", ErrInvalidToolMacro)
	}
	if !isValidToolMacroStatus(status) {
		return fmt.Errorf("%w: invalid status %q", ErrInvalidToolMacro, status)
	}
	if curEpoch < 0 {
		return fmt.Errorf("%w: negative curEpoch %d", ErrInvalidToolMacro, curEpoch)
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin SetToolMacroStatus tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	res, err := tx.ExecContext(ctx, `
		UPDATE tool_macros
		SET status = ?,
		    last_used_epoch = CASE WHEN ? = 'active' THEN MAX(last_used_epoch, ?) ELSE last_used_epoch END,
		    updated_at = ?
		WHERE id = ?;`,
		status, status, curEpoch, nowUnix, macroID,
	)
	if err != nil {
		return fmt.Errorf("db: set tool_macro status %s: %w", macroID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: set tool_macro status rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrToolMacroNotFound, macroID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit SetToolMacroStatus tx: %w", err)
	}
	return nil
}

const toolCommandLogSelectColumns = `
	id, session_id, project_id, turn_seq, runner, command_text,
	structural_fp, is_error, mined_at, created_at
`

func scanToolCommandLogEntry(sc proposalRowScanner) (ToolCommandLogEntry, error) {
	var (
		e         ToolCommandLogEntry
		projectID sql.NullString
		isErrInt  int
		minedAt   sql.NullInt64
	)
	if err := sc.Scan(
		&e.ID, &e.SessionID, &projectID, &e.TurnSeq, &e.Runner, &e.CommandText,
		&e.StructuralFP, &isErrInt, &minedAt, &e.CreatedAt,
	); err != nil {
		return ToolCommandLogEntry{}, err
	}
	e.IsError = isErrInt != 0
	if projectID.Valid {
		v := projectID.String
		e.ProjectID = &v
	}
	if minedAt.Valid {
		v := minedAt.Int64
		e.MinedAt = &v
	}
	return e, nil
}

// AppendToolCommandLog validates and appends a tool command telemetry entry into tool_command_log.
func (s *Store) AppendToolCommandLog(ctx context.Context, e ToolCommandLogEntry) (retErr error) {
	sessionID := strings.TrimSpace(e.SessionID)
	if sessionID == "" {
		return fmt.Errorf("%w: empty session_id", ErrInvalidToolCommandLog)
	}
	if !isValidToolRunner(e.Runner) {
		return fmt.Errorf("%w: invalid runner %q", ErrInvalidToolCommandLog, e.Runner)
	}
	if strings.TrimSpace(e.CommandText) == "" {
		return fmt.Errorf("%w: empty command_text", ErrInvalidToolCommandLog)
	}
	if strings.TrimSpace(e.StructuralFP) == "" {
		return fmt.Errorf("%w: empty structural_fp", ErrInvalidToolCommandLog)
	}
	if e.TurnSeq < 0 {
		return fmt.Errorf("%w: negative turn_seq %d", ErrInvalidToolCommandLog, e.TurnSeq)
	}

	createdAt := e.CreatedAt
	if createdAt == 0 && s.clock != nil {
		createdAt = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin AppendToolCommandLog tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tool_command_log (
			session_id, project_id, turn_seq, runner, command_text,
			structural_fp, is_error, mined_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		sessionID, nullableTrimmedString(e.ProjectID), e.TurnSeq, e.Runner,
		e.CommandText, e.StructuralFP, boolToInt(e.IsError),
		nullableInt64(e.MinedAt), createdAt,
	); err != nil {
		return fmt.Errorf("db: append tool_command_log: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit AppendToolCommandLog tx: %w", err)
	}
	return nil
}

// ListUnminedToolCommands returns unmined (mined_at IS NULL) tool_command_log entries in
// chronological id ASC order from the read-only pool, optionally filtered by projectID.
func (s *Store) ListUnminedToolCommands(ctx context.Context, projectID string, limit int) ([]ToolCommandLogEntry, error) {
	if limit <= 0 {
		limit = defaultToolCommandListLimit
	} else if limit > maxToolCommandListLimit {
		limit = maxToolCommandListLimit
	}

	proj := strings.TrimSpace(projectID)
	var (
		rows *sql.Rows
		err  error
	)
	if proj == "" {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+toolCommandLogSelectColumns+`
			 FROM tool_command_log
			 WHERE mined_at IS NULL
			 ORDER BY id ASC
			 LIMIT ?;`,
			limit,
		)
	} else {
		rows, err = s.reader.QueryContext(ctx,
			`SELECT `+toolCommandLogSelectColumns+`
			 FROM tool_command_log
			 WHERE project_id = ? AND mined_at IS NULL
			 ORDER BY id ASC
			 LIMIT ?;`,
			proj, limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("db: list unmined tool_command_log: %w", err)
	}

	out := make([]ToolCommandLogEntry, 0)
	for rows.Next() {
		e, serr := scanToolCommandLogEntry(rows)
		if serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("db: scan tool_command_log: %w", serr), cerr)
		}
		out = append(out, e)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("db: iterate tool_command_log: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close tool_command_log rows: %w", cerr)
	}
	return out, nil
}

// MarkToolCommandsMinedAndPrune atomically stamps mined_at on the specified command log IDs
// and prunes entries exceeding maxAgeSec (when > 0) and/or exceeding maxRows (when > 0).
func (s *Store) MarkToolCommandsMinedAndPrune(ctx context.Context, ids []int64, nowUnix int64, maxAgeSec int64, maxRows int) (retErr error) {
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}

	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin MarkToolCommandsMinedAndPrune tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	for start := 0; start < len(ids); start += toolCommandChunkSize {
		end := start + toolCommandChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, 0, len(chunk)+1)
		args = append(args, nowUnix)
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tool_command_log SET mined_at = ? WHERE id IN (`+placeholders+`);`,
			args...,
		); err != nil {
			return fmt.Errorf("db: mark tool_command_log mined: %w", err)
		}
	}

	if maxAgeSec > 0 {
		cutoff := nowUnix - maxAgeSec
		if _, err := tx.ExecContext(ctx, `DELETE FROM tool_command_log WHERE created_at <= ?;`, cutoff); err != nil {
			return fmt.Errorf("db: prune expired tool_command_log: %w", err)
		}
	}

	if maxRows > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM tool_command_log
			WHERE id NOT IN (
				SELECT id FROM tool_command_log
				ORDER BY id DESC
				LIMIT ?
			);`,
			maxRows,
		); err != nil {
			return fmt.Errorf("db: prune excess tool_command_log rows: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit MarkToolCommandsMinedAndPrune tx: %w", err)
	}
	return nil
}

// QuotaUsageTotals aggregates hourly token, request, and estimated USD usage for a quota bucket.
type QuotaUsageTotals struct {
	Requests            int64   `json:"requests"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	CachedInputTokens   int64   `json:"cached_input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	ReasoningTokens     int64   `json:"reasoning_tokens"`
	EstimatedUSD        float64 `json:"estimated_usd"`
}

// AddQuotaUsageHourly atomically inserts or accumulates hourly usage totals for bucket and hourUnix.
func (s *Store) AddQuotaUsageHourly(ctx context.Context, bucket string, hourUnix int64, delta QuotaUsageTotals, nowUnix int64) error {
	b := strings.TrimSpace(bucket)
	if b == "" {
		return errors.New("db: empty quota bucket")
	}
	if nowUnix == 0 && s.clock != nil {
		nowUnix = s.clock.Now().Unix()
	}
	if _, err := s.writer.ExecContext(ctx, `
		INSERT INTO quota_usage_hourly (
			bucket, hour_unix, requests, uncached_input_tokens, cached_input_tokens,
			output_tokens, reasoning_tokens, estimated_usd, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket, hour_unix) DO UPDATE SET
			requests = quota_usage_hourly.requests + excluded.requests,
			uncached_input_tokens = quota_usage_hourly.uncached_input_tokens + excluded.uncached_input_tokens,
			cached_input_tokens = quota_usage_hourly.cached_input_tokens + excluded.cached_input_tokens,
			output_tokens = quota_usage_hourly.output_tokens + excluded.output_tokens,
			reasoning_tokens = quota_usage_hourly.reasoning_tokens + excluded.reasoning_tokens,
			estimated_usd = quota_usage_hourly.estimated_usd + excluded.estimated_usd,
			updated_at = excluded.updated_at;`,
		b, hourUnix, delta.Requests, delta.UncachedInputTokens, delta.CachedInputTokens,
		delta.OutputTokens, delta.ReasoningTokens, delta.EstimatedUSD, nowUnix,
	); err != nil {
		return fmt.Errorf("db: add quota_usage_hourly %q: %w", b, err)
	}
	return nil
}

// QueryQuotaUsageWindow returns summed hourly usage totals for bucket over [sinceHourUnix, untilHourUnix)
// from the read-only pool.
func (s *Store) QueryQuotaUsageWindow(ctx context.Context, bucket string, sinceHourUnix, untilHourUnix int64) (QuotaUsageTotals, error) {
	b := strings.TrimSpace(bucket)
	if b == "" {
		return QuotaUsageTotals{}, errors.New("db: empty quota bucket")
	}
	var totals QuotaUsageTotals
	if err := s.reader.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(requests), 0),
			COALESCE(SUM(uncached_input_tokens), 0),
			COALESCE(SUM(cached_input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(estimated_usd), 0.0)
		FROM quota_usage_hourly
		WHERE bucket = ? AND hour_unix >= ? AND hour_unix < ?;`,
		b, sinceHourUnix, untilHourUnix,
	).Scan(
		&totals.Requests,
		&totals.UncachedInputTokens,
		&totals.CachedInputTokens,
		&totals.OutputTokens,
		&totals.ReasoningTokens,
		&totals.EstimatedUSD,
	); err != nil {
		return QuotaUsageTotals{}, fmt.Errorf("db: query quota_usage_hourly window %q: %w", b, err)
	}
	return totals, nil
}

// PruneQuotaUsageHourly deletes quota_usage_hourly rows strictly older than cutoffHourUnix
// and returns the number of deleted rows.
func (s *Store) PruneQuotaUsageHourly(ctx context.Context, cutoffHourUnix int64) (int64, error) {
	res, err := s.writer.ExecContext(ctx,
		`DELETE FROM quota_usage_hourly WHERE hour_unix < ?;`,
		cutoffHourUnix,
	)
	if err != nil {
		return 0, fmt.Errorf("db: prune quota_usage_hourly: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("db: prune quota_usage_hourly rows affected: %w", err)
	}
	return n, nil
}

// PasskeyRecord represents a stored WebAuthn passkey credential.
type PasskeyRecord struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	PublicKeyCOSE []byte   `json:"-"`
	Alg           int      `json:"alg"`
	AAGUID        string   `json:"aaguid,omitempty"`
	Transports    []string `json:"transports"`
	SignCount     uint32   `json:"sign_count"`
	CreatedAt     int64    `json:"created_at"`
	LastUsedAt    *int64   `json:"last_used_at,omitempty"`
}

// CountPasskeys returns the total number of registered WebAuthn passkeys.
func (s *Store) CountPasskeys(ctx context.Context) (int, error) {
	var count int
	if err := s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM webauthn_credentials;`).Scan(&count); err != nil {
		return 0, fmt.Errorf("db: count passkeys: %w", err)
	}
	return count, nil
}

// ListPasskeys returns all registered WebAuthn passkeys ordered by creation time descending.
func (s *Store) ListPasskeys(ctx context.Context) ([]PasskeyRecord, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, name, public_key_cose, alg, aaguid, transports_json, sign_count, created_at, last_used_at
		FROM webauthn_credentials
		ORDER BY created_at DESC, id ASC;`)
	if err != nil {
		return nil, fmt.Errorf("db: list passkeys: %w", err)
	}
	out := make([]PasskeyRecord, 0)
	for rows.Next() {
		var (
			rec        PasskeyRecord
			transJSON  string
			signCount  int64
			lastUsedAt sql.NullInt64
		)
		if serr := rows.Scan(&rec.ID, &rec.Name, &rec.PublicKeyCOSE, &rec.Alg, &rec.AAGUID, &transJSON, &signCount, &rec.CreatedAt, &lastUsedAt); serr != nil {
			return nil, errors.Join(fmt.Errorf("db: scan passkey: %w", serr), rows.Close())
		}
		if signCount >= 0 {
			rec.SignCount = uint32(signCount)
		}
		if lastUsedAt.Valid {
			v := lastUsedAt.Int64
			rec.LastUsedAt = &v
		}
		if transJSON != "" {
			if jerr := json.Unmarshal([]byte(transJSON), &rec.Transports); jerr != nil {
				rec.Transports = []string{}
			}
		}
		if rec.Transports == nil {
			rec.Transports = []string{}
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, errors.Join(fmt.Errorf("db: iterate passkeys: %w", rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close passkeys rows: %w", cerr)
	}
	return out, nil
}

// GetPasskey loads a single WebAuthn passkey by credential ID.
func (s *Store) GetPasskey(ctx context.Context, id string) (PasskeyRecord, bool, error) {
	k := strings.TrimSpace(id)
	if k == "" {
		return PasskeyRecord{}, false, nil
	}
	var (
		rec        PasskeyRecord
		transJSON  string
		signCount  int64
		lastUsedAt sql.NullInt64
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, name, public_key_cose, alg, aaguid, transports_json, sign_count, created_at, last_used_at
		FROM webauthn_credentials
		WHERE id = ?;`, k,
	).Scan(&rec.ID, &rec.Name, &rec.PublicKeyCOSE, &rec.Alg, &rec.AAGUID, &transJSON, &signCount, &rec.CreatedAt, &lastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PasskeyRecord{}, false, nil
	}
	if err != nil {
		return PasskeyRecord{}, false, fmt.Errorf("db: get passkey %q: %w", k, err)
	}
	if signCount >= 0 {
		rec.SignCount = uint32(signCount)
	}
	if lastUsedAt.Valid {
		v := lastUsedAt.Int64
		rec.LastUsedAt = &v
	}
	if transJSON != "" {
		if jerr := json.Unmarshal([]byte(transJSON), &rec.Transports); jerr != nil {
			rec.Transports = []string{}
		}
	}
	if rec.Transports == nil {
		rec.Transports = []string{}
	}
	return rec, true, nil
}

// CreatePasskey persists a newly registered WebAuthn passkey credential.
func (s *Store) CreatePasskey(ctx context.Context, rec PasskeyRecord) error {
	if strings.TrimSpace(rec.ID) == "" {
		return errors.New("db: empty passkey id")
	}
	if len(rec.PublicKeyCOSE) == 0 {
		return errors.New("db: empty passkey public key")
	}
	trans := rec.Transports
	if trans == nil {
		trans = []string{}
	}
	transJSON, err := json.Marshal(trans)
	if err != nil {
		return fmt.Errorf("db: marshal passkey transports: %w", err)
	}
	_, err = s.writer.ExecContext(ctx, `
		INSERT INTO webauthn_credentials(id, name, public_key_cose, alg, aaguid, transports_json, sign_count, created_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL);`,
		rec.ID, rec.Name, rec.PublicKeyCOSE, rec.Alg, rec.AAGUID, string(transJSON), int64(rec.SignCount), rec.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("db: insert passkey %q: %w", rec.ID, err)
	}
	return nil
}

// RenamePasskey updates the display name of an existing passkey and reports whether a row matched.
func (s *Store) RenamePasskey(ctx context.Context, id, name string) (bool, error) {
	res, err := s.writer.ExecContext(ctx, `UPDATE webauthn_credentials SET name = ? WHERE id = ?;`, name, id)
	if err != nil {
		return false, fmt.Errorf("db: rename passkey %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: rename passkey rows affected: %w", err)
	}
	return n > 0, nil
}

// UpdatePasskeyUsage records the updated sign_count and last_used_at timestamp after a successful login.
func (s *Store) UpdatePasskeyUsage(ctx context.Context, id string, signCount uint32, usedAt int64) error {
	if _, err := s.writer.ExecContext(ctx,
		`UPDATE webauthn_credentials SET sign_count = ?, last_used_at = ? WHERE id = ?;`,
		int64(signCount), usedAt, id,
	); err != nil {
		return fmt.Errorf("db: update passkey usage %q: %w", id, err)
	}
	return nil
}

// DeletePasskey removes a passkey by ID and reports whether a row was deleted.
func (s *Store) DeletePasskey(ctx context.Context, id string) (bool, error) {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM webauthn_credentials WHERE id = ?;`, id)
	if err != nil {
		return false, fmt.Errorf("db: delete passkey %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: delete passkey rows affected: %w", err)
	}
	return n > 0, nil
}

// PromptDraftRecord represents a shared new-session prompt draft stored in SQLite.
type PromptDraftRecord struct {
	ID               string  `json:"id"`
	PrimaryProjectID *string `json:"primary_project_id,omitempty"`
	PayloadJSON      string  `json:"payload_json"`
	CreatedAt        int64   `json:"created_at"`
	UpdatedAt        int64   `json:"updated_at"`
}

// SessionDraftInputRecord represents a shared unsent reply buffer for an existing session.
type SessionDraftInputRecord struct {
	SessionID       string `json:"session_id"`
	Text            string `json:"text"`
	AttachmentsJSON string `json:"attachments_json"`
	UpdatedAt       int64  `json:"updated_at"`
}

// ListPromptDrafts returns shared prompt drafts ordered deterministically by created_at DESC, id ASC.
func (s *Store) ListPromptDrafts(ctx context.Context, limit int) ([]PromptDraftRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, primary_project_id, payload_json, created_at, updated_at
		FROM prompt_drafts
		ORDER BY created_at DESC, id ASC
		LIMIT ?;`, limit)
	if err != nil {
		return nil, fmt.Errorf("db: list prompt drafts: %w", err)
	}
	out := make([]PromptDraftRecord, 0)
	for rows.Next() {
		var (
			rec  PromptDraftRecord
			proj sql.NullString
		)
		if serr := rows.Scan(&rec.ID, &proj, &rec.PayloadJSON, &rec.CreatedAt, &rec.UpdatedAt); serr != nil {
			return nil, errors.Join(fmt.Errorf("db: scan prompt draft: %w", serr), rows.Close())
		}
		if proj.Valid && proj.String != "" {
			v := proj.String
			rec.PrimaryProjectID = &v
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, errors.Join(fmt.Errorf("db: iterate prompt drafts: %w", rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close prompt drafts rows: %w", cerr)
	}
	return out, nil
}

// UpsertPromptDraft inserts or updates a shared prompt draft while preserving original created_at.
// It delegates to UpsertPromptDraftIfNotConsumed and discards the consumed-session identifier and
// applied flag, so drafts already claimed by a session-creation idempotency row are never resurrected.
func (s *Store) UpsertPromptDraft(ctx context.Context, rec PromptDraftRecord) error {
	_, _, err := s.UpsertPromptDraftIfNotConsumed(ctx, rec)
	return err
}

// UpsertPromptDraftIfNotConsumed inserts or updates a shared prompt draft unless the draft was
// already consumed by a session-creation idempotency row ("draft:"+rec.ID). When the draft is
// consumed it returns the consuming session ID with applied=false and leaves prompt_drafts
// untouched; when the write is stale (updated_at < stored) it skips SyncBlobRefsTx and returns
// ("", false, nil); otherwise it writes the row, syncs blob_refs, and returns ("", true, nil).
func (s *Store) UpsertPromptDraftIfNotConsumed(ctx context.Context, rec PromptDraftRecord) (consumedSessionID string, applied bool, err error) {
	if strings.TrimSpace(rec.ID) == "" {
		return "", false, errors.New("db: empty prompt draft id")
	}
	if !json.Valid([]byte(rec.PayloadJSON)) {
		return "", false, errors.New("db: prompt draft payload_json must be valid JSON")
	}
	var proj sql.NullString
	if rec.PrimaryProjectID != nil && strings.TrimSpace(*rec.PrimaryProjectID) != "" {
		proj = sql.NullString{String: strings.TrimSpace(*rec.PrimaryProjectID), Valid: true}
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("db: begin UpsertPromptDraftIfNotConsumed tx: %w", err)
	}
	defer rollbackInto(tx, &err)

	var existing string
	qerr := tx.QueryRowContext(ctx, `
		SELECT sci.session_id
		FROM session_create_idempotency sci
		INNER JOIN sessions s ON s.id = sci.session_id
		WHERE sci.idempotency_key = ?
		LIMIT 1;`, "draft:"+rec.ID).Scan(&existing)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return "", false, fmt.Errorf("db: check prompt draft %q consumption: %w", rec.ID, qerr)
	}
	if qerr == nil {
		// Draft already consumed: report the owning session without writing prompt_drafts.
		return existing, false, nil
	}
	res, xerr := tx.ExecContext(ctx, `
		INSERT INTO prompt_drafts(id, primary_project_id, payload_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			primary_project_id = excluded.primary_project_id,
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at
		WHERE excluded.updated_at >= prompt_drafts.updated_at;`,
		rec.ID, proj, rec.PayloadJSON, rec.CreatedAt, rec.UpdatedAt,
	)
	if xerr != nil {
		return "", false, fmt.Errorf("db: upsert prompt draft %q: %w", rec.ID, xerr)
	}
	rows, rerr := res.RowsAffected()
	if rerr != nil {
		return "", false, fmt.Errorf("db: upsert prompt draft %q rows affected: %w", rec.ID, rerr)
	}
	if rows == 0 {
		// Stale write (updated_at < stored): skip SyncBlobRefsTx so newer blob_refs stay intact.
		return "", false, nil
	}
	if serr := SyncBlobRefsTx(ctx, tx, BlobRefOwnerPromptDraft, rec.ID, []string{rec.PayloadJSON}, rec.UpdatedAt); serr != nil {
		return "", false, serr
	}
	if cerr := tx.Commit(); cerr != nil {
		return "", false, fmt.Errorf("db: commit UpsertPromptDraftIfNotConsumed tx: %w", cerr)
	}
	return "", true, nil
}

// DeletePromptDraft removes a shared prompt draft by ID.
func (s *Store) DeletePromptDraft(ctx context.Context, id string) (bool, error) {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM prompt_drafts WHERE id = ?;`, id)
	if err != nil {
		return false, fmt.Errorf("db: delete prompt draft %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: delete prompt draft rows affected: %w", err)
	}
	return n > 0, nil
}

// advanceForcedDraftTimestamp computes the effective timestamp for a forced draft clear.
// It clamps caller-supplied timestamps to MaxDraftUpdatedAtMs and advances monotonically past
// existingUpdated, saturating at MaxDraftUpdatedAtMs (an already-corrupted row above the cap is
// returned unchanged so it neither moves backwards nor overflows math.MaxInt64).
func advanceForcedDraftTimestamp(nowMs, existingUpdated int64) int64 {
	targetTs := nowMs
	if targetTs > MaxDraftUpdatedAtMs {
		targetTs = MaxDraftUpdatedAtMs
	}
	if targetTs <= existingUpdated {
		if existingUpdated >= MaxDraftUpdatedAtMs {
			return existingUpdated
		}
		return existingUpdated + 1
	}
	return targetTs
}

// DeletePromptDraftIfNotNewer removes a shared prompt draft unless the caller's timestamp is
// stale (older than the stored row and not forced). Forced deletes and same-millisecond deletes
// advance effectiveUpdatedAt past the stored timestamp so clients converge on a newer version.
func (s *Store) DeletePromptDraftIfNotNewer(ctx context.Context, id string, updatedAt int64, force bool) (deleted bool, effectiveUpdatedAt int64, applied bool, err error) {
	if strings.TrimSpace(id) == "" {
		return false, 0, false, errors.New("db: empty prompt draft id")
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, false, fmt.Errorf("db: begin DeletePromptDraftIfNotNewer tx: %w", err)
	}
	defer rollbackInto(tx, &err)
	var existingUpdated int64
	exists := true
	if qerr := tx.QueryRowContext(ctx, `SELECT updated_at FROM prompt_drafts WHERE id = ?;`, id).Scan(&existingUpdated); qerr != nil {
		if !errors.Is(qerr, sql.ErrNoRows) {
			return false, 0, false, fmt.Errorf("db: query prompt draft %q: %w", id, qerr)
		}
		exists = false
	}
	if exists && !force && updatedAt < existingUpdated {
		return false, existingUpdated, false, nil
	}
	effective := updatedAt
	switch {
	case force:
		if exists {
			effective = advanceForcedDraftTimestamp(updatedAt, existingUpdated)
		} else if effective > MaxDraftUpdatedAtMs {
			effective = MaxDraftUpdatedAtMs
		}
	case exists && updatedAt < existingUpdated:
		effective = existingUpdated
	}
	if !exists {
		return false, effective, true, nil
	}
	if _, derr := tx.ExecContext(ctx, `DELETE FROM prompt_drafts WHERE id = ?;`, id); derr != nil {
		return false, 0, false, fmt.Errorf("db: delete prompt draft %q: %w", id, derr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, 0, false, fmt.Errorf("db: commit DeletePromptDraftIfNotNewer %q: %w", id, cerr)
	}
	return true, effective, true, nil
}

// DeletePromptDraftTx removes a shared prompt draft inside tx and reports whether a row was
// deleted, so a session-creation transaction can consume the draft atomically.
func (s *Store) DeletePromptDraftTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	if tx == nil {
		return false, errors.New("db: nil tx")
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM prompt_drafts WHERE id = ?;`, id)
	if err != nil {
		return false, fmt.Errorf("db: delete prompt draft %q in tx: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: delete prompt draft rows affected in tx: %w", err)
	}
	return n > 0, nil
}

// rowQueryer is satisfied by *sql.DB and *sql.Tx for single-row reads.
type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lookupSessionCreateIdempotency resolves the first matching idempotency key against
// session_create_idempotency joined with live sessions rows.
func lookupSessionCreateIdempotency(ctx context.Context, q rowQueryer, keys []string) (string, bool, error) {
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		var sessionID string
		err := q.QueryRowContext(ctx, `
			SELECT sci.session_id
			FROM session_create_idempotency sci
			INNER JOIN sessions s ON s.id = sci.session_id
			WHERE sci.idempotency_key = ?
			LIMIT 1;`, key).Scan(&sessionID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("db: lookup session create idempotency %q: %w", key, err)
		}
		return sessionID, true, nil
	}
	return "", false, nil
}

// LookupSessionCreateIdempotency resolves the first matching trimmed key from the read-only pool.
// It returns ("", false, nil) when no key maps to a live session.
func (s *Store) LookupSessionCreateIdempotency(ctx context.Context, keys []string) (string, bool, error) {
	return lookupSessionCreateIdempotency(ctx, s.reader, keys)
}

// LookupSessionCreateIdempotencyTx resolves the first matching trimmed key inside tx.
// It returns ("", false, nil) when no key maps to a live session.
func (s *Store) LookupSessionCreateIdempotencyTx(ctx context.Context, tx *sql.Tx, keys []string) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("db: nil tx")
	}
	return lookupSessionCreateIdempotency(ctx, tx, keys)
}

// lookupSessionCreateIdempotencyRequestHash resolves the request hash recorded for the first
// candidate idempotency key that maps to a live session, joining session_create_idempotency
// with sessions so keys bound to deleted sessions never conflict.
func lookupSessionCreateIdempotencyRequestHash(ctx context.Context, q rowQueryer, keys []string) (string, bool, error) {
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		var hash string
		err := q.QueryRowContext(ctx, `
			SELECT COALESCE(sci.request_hash, '')
			FROM session_create_idempotency sci
			INNER JOIN sessions s ON s.id = sci.session_id
			WHERE sci.idempotency_key = ?
			LIMIT 1;`, key).Scan(&hash)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("db: lookup session create idempotency request hash %q: %w", key, err)
		}
		return strings.TrimSpace(hash), true, nil
	}
	return "", false, nil
}

// LookupSessionCreateIdempotencyRequestHash resolves the request hash recorded for the first
// matching trimmed key from the read-only pool. It returns ("", false, nil) when no key maps to
// a live session; an empty hash (legacy or hash-less rows) never conflicts with a new request.
func (s *Store) LookupSessionCreateIdempotencyRequestHash(ctx context.Context, keys []string) (string, bool, error) {
	return lookupSessionCreateIdempotencyRequestHash(ctx, s.reader, keys)
}

// LookupSessionCreateIdempotencyRequestHashTx resolves the request hash recorded for the first
// matching trimmed key inside tx, so a session-create transaction can re-check an idempotency
// key that was claimed by a concurrent request between the pre-transaction lookup and the tx.
func (s *Store) LookupSessionCreateIdempotencyRequestHashTx(ctx context.Context, tx *sql.Tx, keys []string) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("db: nil tx")
	}
	return lookupSessionCreateIdempotencyRequestHash(ctx, tx, keys)
}

// LookupRecentActiveSessionByRequestHashTx finds the newest first-turn session created for
// requestHash at or after minCreatedAt that is still actively working. It returns ("", false, nil)
// for an empty hash or when no such session exists.
func (s *Store) LookupRecentActiveSessionByRequestHashTx(ctx context.Context, tx *sql.Tx, requestHash string, minCreatedAt int64) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("db: nil tx")
	}
	hash := strings.TrimSpace(requestHash)
	if hash == "" {
		return "", false, nil
	}
	var sessionID string
	err := tx.QueryRowContext(ctx, `
		SELECT sci.session_id
		FROM session_create_idempotency sci
		INNER JOIN sessions s ON s.id = sci.session_id
		WHERE sci.request_hash = ?
			AND sci.created_at >= ?
			AND s.attention_state IN ('running', 'waiting_exec')
			AND s.turn_count = 1
		ORDER BY sci.created_at DESC, sci.session_id DESC
		LIMIT 1;`, hash, minCreatedAt).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("db: lookup recent active session by request hash %q: %w", hash, err)
	}
	return sessionID, true, nil
}

// RecordSessionCreateIdempotencyTx records deduplicated trimmed keys for sessionID inside tx.
// When no key is supplied but requestHash is non-empty, it records the synthetic "session:<id>"
// key so request-hash retries still resolve. When neither is present it is a no-op.
func (s *Store) RecordSessionCreateIdempotencyTx(ctx context.Context, tx *sql.Tx, sessionID, draftID, requestHash string, keys []string, createdAt int64) error {
	if tx == nil {
		return errors.New("db: nil tx")
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return errors.New("db: empty session_id for session create idempotency")
	}
	hash := strings.TrimSpace(requestHash)
	seen := make(map[string]bool, len(keys)+1)
	ordered := make([]string, 0, len(keys)+1)
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		ordered = append(ordered, key)
	}
	if len(ordered) == 0 && hash != "" {
		ordered = append(ordered, "session:"+sid)
	}
	if len(ordered) == 0 {
		return nil
	}
	at := createdAt
	if at == 0 && s.clock != nil {
		at = s.clock.Now().Unix()
	}
	for _, key := range ordered {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_create_idempotency(idempotency_key, session_id, draft_id, request_hash, created_at)
			VALUES (?, ?, ?, ?, ?);`,
			key, sid, draftID, hash, at,
		); err != nil {
			return fmt.Errorf("db: record session create idempotency key %q for session %s: %w", key, sid, err)
		}
	}
	return nil
}

// ListSessionDraftInputs returns shared unsent session reply inputs ordered by updated_at DESC.
func (s *Store) ListSessionDraftInputs(ctx context.Context, limit int) ([]SessionDraftInputRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT session_id, text, attachments_json, updated_at
		FROM session_draft_inputs
		WHERE trim(text) != '' OR (trim(attachments_json) != '' AND trim(attachments_json) != '[]')
		ORDER BY updated_at DESC, session_id ASC
		LIMIT ?;`, limit)
	if err != nil {
		return nil, fmt.Errorf("db: list session draft inputs: %w", err)
	}
	out := make([]SessionDraftInputRecord, 0)
	for rows.Next() {
		var rec SessionDraftInputRecord
		if serr := rows.Scan(&rec.SessionID, &rec.Text, &rec.AttachmentsJSON, &rec.UpdatedAt); serr != nil {
			return nil, errors.Join(fmt.Errorf("db: scan session draft input: %w", serr), rows.Close())
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, errors.Join(fmt.Errorf("db: iterate session draft inputs: %w", rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close session draft inputs rows: %w", cerr)
	}
	return out, nil
}

// GetSessionDraftInput returns the draft input row for sessionID when present.
func (s *Store) GetSessionDraftInput(ctx context.Context, sessionID string) (SessionDraftInputRecord, bool, error) {
	var rec SessionDraftInputRecord
	if strings.TrimSpace(sessionID) == "" {
		return rec, false, errors.New("db: empty session_id for draft input")
	}
	err := s.reader.QueryRowContext(ctx, `
		SELECT session_id, text, attachments_json, updated_at
		FROM session_draft_inputs
		WHERE session_id = ?;`, sessionID).Scan(&rec.SessionID, &rec.Text, &rec.AttachmentsJSON, &rec.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionDraftInputRecord{}, false, nil
		}
		return SessionDraftInputRecord{}, false, fmt.Errorf("db: get session draft input %q: %w", sessionID, err)
	}
	return rec, true, nil
}

// UpsertSessionDraftInput inserts or updates an unsent session reply buffer when updated_at is not older.
func (s *Store) UpsertSessionDraftInput(ctx context.Context, rec SessionDraftInputRecord) error {
	_, err := s.UpsertSessionDraftInputApplied(ctx, rec)
	return err
}

// UpsertSessionDraftInputApplied inserts or updates an unsent session reply buffer and reports
// whether the row was applied. Equal-millisecond writes lose to existing empty tombstones.
func (s *Store) UpsertSessionDraftInputApplied(ctx context.Context, rec SessionDraftInputRecord) (bool, error) {
	if strings.TrimSpace(rec.SessionID) == "" {
		return false, errors.New("db: empty session_id for draft input")
	}
	attJSON := rec.AttachmentsJSON
	if strings.TrimSpace(attJSON) == "" {
		attJSON = "[]"
	}
	if !json.Valid([]byte(attJSON)) {
		return false, errors.New("db: session draft attachments_json must be valid JSON")
	}
	res, err := s.writer.ExecContext(ctx, `
		INSERT INTO session_draft_inputs(session_id, text, attachments_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			text = excluded.text,
			attachments_json = excluded.attachments_json,
			updated_at = excluded.updated_at
		WHERE excluded.updated_at > session_draft_inputs.updated_at
		   OR (
		     excluded.updated_at = session_draft_inputs.updated_at
		     AND (trim(session_draft_inputs.text) != '' OR (trim(session_draft_inputs.attachments_json) != '' AND trim(session_draft_inputs.attachments_json) != '[]'))
		   );`,
		rec.SessionID, rec.Text, attJSON, rec.UpdatedAt,
	)
	if err != nil {
		return false, fmt.Errorf("db: upsert session draft input %q: %w", rec.SessionID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: upsert session draft input rows affected: %w", err)
	}
	return n > 0, nil
}

// ClearSessionDraftInput writes an empty tombstone row for sessionID. It reports whether the
// previous row was non-empty, the effective timestamp stored, and whether the clear was applied.
func (s *Store) ClearSessionDraftInput(ctx context.Context, sessionID string, updatedAt int64, force bool) (deleted bool, effectiveUpdatedAt int64, applied bool, err error) {
	if strings.TrimSpace(sessionID) == "" {
		return false, 0, false, errors.New("db: empty session_id for draft input")
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, false, fmt.Errorf("db: begin ClearSessionDraftInput tx: %w", err)
	}
	defer rollbackInto(tx, &err)
	var (
		existingText    string
		existingAttJSON string
		existingUpdated int64
	)
	exists := true
	if qerr := tx.QueryRowContext(ctx, `
		SELECT text, attachments_json, updated_at
		FROM session_draft_inputs
		WHERE session_id = ?;`, sessionID).Scan(&existingText, &existingAttJSON, &existingUpdated); qerr != nil {
		if !errors.Is(qerr, sql.ErrNoRows) {
			return false, 0, false, fmt.Errorf("db: query session draft input %q: %w", sessionID, qerr)
		}
		exists = false
	}
	wasNonEmpty := exists && (strings.TrimSpace(existingText) != "" || (strings.TrimSpace(existingAttJSON) != "" && strings.TrimSpace(existingAttJSON) != "[]"))
	if !force && exists && updatedAt < existingUpdated {
		return false, existingUpdated, false, nil
	}
	targetTs := updatedAt
	if force {
		if exists {
			targetTs = advanceForcedDraftTimestamp(updatedAt, existingUpdated)
		} else if targetTs > MaxDraftUpdatedAtMs {
			targetTs = MaxDraftUpdatedAtMs
		}
	}
	if _, uerr := tx.ExecContext(ctx, `
		INSERT INTO session_draft_inputs(session_id, text, attachments_json, updated_at)
		VALUES (?, '', '[]', ?)
		ON CONFLICT(session_id) DO UPDATE SET
			text = '',
			attachments_json = '[]',
			updated_at = excluded.updated_at;`,
		sessionID, targetTs,
	); uerr != nil {
		return false, 0, false, fmt.Errorf("db: upsert session draft input tombstone %q: %w", sessionID, uerr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, 0, false, fmt.Errorf("db: commit ClearSessionDraftInput %q: %w", sessionID, cerr)
	}
	return wasNonEmpty, targetTs, true, nil
}

// ClearMatchingSessionDraftInput atomically writes an empty tombstone row for sessionID only
// when the existing row's trimmed text equals trimmedContent. Missing rows, tombstones, and
// concurrent edits with different text are left untouched. An empty trimmedContent never clears.
func (s *Store) ClearMatchingSessionDraftInput(ctx context.Context, sessionID string, trimmedContent string, nowMs int64) (deleted bool, effectiveUpdatedAt int64, applied bool, err error) {
	if strings.TrimSpace(sessionID) == "" {
		return false, 0, false, errors.New("db: empty session_id for draft input")
	}
	trimmedContent = strings.TrimSpace(trimmedContent)
	if trimmedContent == "" {
		return false, 0, false, nil
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, false, fmt.Errorf("db: begin ClearMatchingSessionDraftInput tx: %w", err)
	}
	defer rollbackInto(tx, &err)
	var (
		existingText    string
		existingUpdated int64
	)
	if qerr := tx.QueryRowContext(ctx, `
		SELECT text, updated_at
		FROM session_draft_inputs
		WHERE session_id = ?;`, sessionID).Scan(&existingText, &existingUpdated); qerr != nil {
		if errors.Is(qerr, sql.ErrNoRows) {
			return false, 0, false, nil
		}
		return false, 0, false, fmt.Errorf("db: query session draft input %q: %w", sessionID, qerr)
	}
	if strings.TrimSpace(existingText) != trimmedContent {
		return false, existingUpdated, false, nil
	}
	targetTs := advanceForcedDraftTimestamp(nowMs, existingUpdated)
	if _, uerr := tx.ExecContext(ctx, `
		INSERT INTO session_draft_inputs(session_id, text, attachments_json, updated_at)
		VALUES (?, '', '[]', ?)
		ON CONFLICT(session_id) DO UPDATE SET
			text = '',
			attachments_json = '[]',
			updated_at = excluded.updated_at;`,
		sessionID, targetTs,
	); uerr != nil {
		return false, 0, false, fmt.Errorf("db: upsert session draft input tombstone %q: %w", sessionID, uerr)
	}
	if cerr := tx.Commit(); cerr != nil {
		return false, 0, false, fmt.Errorf("db: commit ClearMatchingSessionDraftInput %q: %w", sessionID, cerr)
	}
	return true, targetTs, true, nil
}

// DeleteSessionDraftInput removes the unsent reply buffer for sessionID.
func (s *Store) DeleteSessionDraftInput(ctx context.Context, sessionID string) (bool, error) {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM session_draft_inputs WHERE session_id = ?;`, sessionID)
	if err != nil {
		return false, fmt.Errorf("db: delete session draft input %q: %w", sessionID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: delete session draft input rows affected: %w", err)
	}
	return n > 0, nil
}

// PruneResolvedOutbox deletes resolved outbox_notifications rows whose resolved_at <= cutoffUnix
// and returns the number of deleted rows.
func (s *Store) PruneResolvedOutbox(ctx context.Context, cutoffUnix int64) (int64, error) {
	if cutoffUnix <= 0 {
		return 0, nil
	}
	res, err := s.writer.ExecContext(ctx,
		`DELETE FROM outbox_notifications WHERE resolved_at IS NOT NULL AND resolved_at <= ?;`,
		cutoffUnix,
	)
	if err != nil {
		return 0, fmt.Errorf("db: prune resolved outbox_notifications: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("db: prune resolved outbox_notifications rows affected: %w", err)
	}
	return n, nil
}

// CheckpointWAL truncates the SQLite WAL file and runs PRAGMA optimize on the writer pool
// so deleted rows/sessions reclaim disk space promptly.
func (s *Store) CheckpointWAL(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	if err := s.writer.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("db: wal_checkpoint(TRUNCATE): %w", err)
	}
	if _, err := s.writer.ExecContext(ctx, `PRAGMA optimize;`); err != nil {
		return fmt.Errorf("db: pragma optimize: %w", err)
	}
	return nil
}
