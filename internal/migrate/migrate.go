// Package migrate implements the read-only legacy archive importer (import-hermes)
// producing a frozen 0444 SQLite archive with FTS5 trigram indexing and an atomic
// 5-field unrecovered-message JSONL audit log.
package migrate

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
	_ "modernc.org/sqlite"
)

const (
	// DriverName is the database/sql driver registered by modernc.org/sqlite.
	DriverName = "sqlite"
	// WithheldPrefix marks legacy withheld message placeholders eligible for 3-tier rescue.
	WithheldPrefix = "[Message withheld:"
	// UnrecoveredFilename is the JSONL audit log written inside outDataDir.
	UnrecoveredFilename = "migration-unrecovered.jsonl"
	// DefaultArchiveFilename is the default frozen archive filename inside <outDataDir>/db/.
	DefaultArchiveFilename = "hermes-archive.db"
	// DefaultProjectTokens assigns imported legacy sessions to Projectless General.
	DefaultProjectTokens = "proj:GENERAL"
)

// ImportOptions configures a single idempotent import-hermes run.
type ImportOptions struct {
	StateDBPath  string
	RunsDBPath   string
	KanbanDBPath string
	OutDataDir   string
	OutArchiveDB string
}

// ImportReport summarizes rows read, excluded, rescued, and archived.
type ImportReport struct {
	ArchiveDBPath       string
	UnrecoveredPath     string
	SessionsTotal       int
	SessionsArchived    int
	SessionsExcluded    int
	MessagesArchived    int
	RescuedTier1        int
	RescuedTier2        int
	RescuedTier3        int
	FlowRunsArchived    int
	FlowNodesArchived   int
	FlowEdgesArchived   int
	FlowEventsArchived  int
	KanbanTasksArchived int
	CorruptRanges       []string
}

type unrecoveredRecord struct {
	MessageID   int64   `json:"message_id"`
	SessionID   string  `json:"session_id"`
	Timestamp   float64 `json:"timestamp"`
	RawContent  string  `json:"raw_content"`
	RawMetadata *string `json:"raw_metadata"`
}

// RunCLI parses import-hermes CLI flags, executes ImportHermes, and writes a summary line.
func RunCLI(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("import-hermes", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	stateDB := fs.String("hermes-state-db", "", "path to legacy state.db (read-only)")
	runsDB := fs.String("hermes-runs-db", "", "optional path to legacy runs.db (read-only)")
	kanbanDB := fs.String("hermes-kanban-db", "", "optional path to legacy kanban.db (read-only)")
	outDataDir := fs.String("out-data-dir", "", "output ace-lab data directory")
	outArchiveDB := fs.String("out-archive-db", "", "optional output archive DB path (default <out-data-dir>/db/hermes-archive.db)")
	showHelp := fs.Bool("help", false, "show import-hermes help")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeCLIUsage(stdout)
		}
		return err
	}
	if *showHelp {
		return writeCLIUsage(stdout)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("migrate import-hermes: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	report, err := ImportHermes(context.Background(), ImportOptions{
		StateDBPath:  *stateDB,
		RunsDBPath:   *runsDB,
		KanbanDBPath: *kanbanDB,
		OutDataDir:   *outDataDir,
		OutArchiveDB: *outArchiveDB,
	})
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(
		stdout,
		"Archived %d/%d sessions (%d excluded), %d messages (rescued tier1=%d tier2=%d tier3=%d), %d flow runs, %d kanban tasks -> %s\n",
		report.SessionsArchived, report.SessionsTotal, report.SessionsExcluded,
		report.MessagesArchived, report.RescuedTier1, report.RescuedTier2, report.RescuedTier3,
		report.FlowRunsArchived, report.KanbanTasksArchived, report.ArchiveDBPath,
	)
	return werr
}

func writeCLIUsage(w io.Writer) error {
	_, err := fmt.Fprintln(w, `Usage: ace-migrate import-hermes \
  --hermes-state-db <path/to/state.db> \
  [--hermes-runs-db <path/to/runs.db>] \
  [--hermes-kanban-db <path/to/kanban.db>] \
  --out-data-dir <path/to/ace-lab-data> \
  [--out-archive-db <path/to/ace-lab-data/db/hermes-archive.db>]`)
	return err
}

type legacySources struct {
	sessions      []sourceSession
	msgsBySession map[string][]sourceMessage
	corruptRanges []string
	runs          []flowRunRow
	nodes         []flowNodeRow
	edges         []flowEdgeRow
	flowEvents    []flowEventRow
	kanbanTasks   []kanbanTaskRow
}

func resolveImportPaths(opts ImportOptions) (absOutDataDir, archivePath, unrecoveredPath string, err error) {
	if strings.TrimSpace(opts.StateDBPath) == "" {
		return "", "", "", errors.New("migrate: --hermes-state-db is required")
	}
	if strings.TrimSpace(opts.OutDataDir) == "" {
		return "", "", "", errors.New("migrate: --out-data-dir is required")
	}
	absOutDataDir, err = filepath.Abs(opts.OutDataDir)
	if err != nil {
		return "", "", "", fmt.Errorf("migrate: abs out-data-dir: %w", err)
	}
	archivePath = strings.TrimSpace(opts.OutArchiveDB)
	if archivePath == "" {
		archivePath = filepath.Join(absOutDataDir, "db", DefaultArchiveFilename)
	} else {
		archivePath, err = filepath.Abs(archivePath)
		if err != nil {
			return "", "", "", fmt.Errorf("migrate: abs out-archive-db: %w", err)
		}
	}
	unrecoveredPath = filepath.Join(absOutDataDir, UnrecoveredFilename)
	if err := checkOutputSourceCollision(archivePath, opts.StateDBPath, opts.RunsDBPath, opts.KanbanDBPath); err != nil {
		return "", "", "", err
	}
	return absOutDataDir, archivePath, unrecoveredPath, nil
}

func loadAllLegacySources(ctx context.Context, opts ImportOptions) (src legacySources, retErr error) {
	stateDB, closeState, err := openReadOnlySQLite(ctx, opts.StateDBPath)
	if err != nil {
		return src, err
	}
	defer func() {
		if cerr := closeState(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close state.db: %w", cerr))
		}
	}()

	src.sessions, src.msgsBySession, src.corruptRanges, err = readStateDB(ctx, stateDB)
	if err != nil {
		return src, err
	}

	if strings.TrimSpace(opts.RunsDBPath) != "" {
		runsDB, closeRuns, rerr := openReadOnlySQLite(ctx, opts.RunsDBPath)
		if rerr != nil {
			return src, rerr
		}
		src.runs, src.nodes, src.edges, src.flowEvents, err = readRunsDB(ctx, runsDB)
		cerr := closeRuns()
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: close runs.db: %w", cerr))
		}
		if err != nil {
			return src, err
		}
	}

	if strings.TrimSpace(opts.KanbanDBPath) != "" {
		kanbanDB, closeKanban, kerr := openReadOnlySQLite(ctx, opts.KanbanDBPath)
		if kerr != nil {
			return src, kerr
		}
		src.kanbanTasks, err = readKanbanDB(ctx, kanbanDB)
		cerr := closeKanban()
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: close kanban.db: %w", cerr))
		}
		if err != nil {
			return src, err
		}
	}
	return src, nil
}

func filterAndRescueSessions(
	sessions []sourceSession,
	msgsBySession map[string][]sourceMessage,
	report *ImportReport,
) (keptSessions []sourceSession, keptMessages []archivedMessage, unrecovered []unrecoveredRecord) {
	report.SessionsTotal = len(sessions)

	for _, s := range sessions {
		rawMsgs := msgsBySession[s.id]
		delete(msgsBySession, s.id)
		if len(rawMsgs) == 0 {
			report.SessionsExcluded++
			continue
		}

		var candidateMsgs []archivedMessage
		var candidateUnrec []unrecoveredRecord
		t1, t2, t3 := 0, 0, 0
		substantiveTurns := 0

		for _, m := range rawMsgs {
			rescued, tier, rec := rescueMessage(m)
			if tier == 1 {
				t1++
			} else if tier == 2 {
				t2++
			} else if tier == 3 && rec != nil {
				t3++
				candidateUnrec = append(candidateUnrec, *rec)
			}
			if m.role == "assistant" && (strings.TrimSpace(rescued) != "" || (m.toolCalls.Valid && strings.TrimSpace(m.toolCalls.String) != "")) {
				substantiveTurns++
			}
			candidateMsgs = append(candidateMsgs, archivedMessage{
				id:          m.id,
				sessionID:   m.sessionID,
				role:        m.role,
				content:     rescued,
				toolCalls:   m.toolCalls,
				timestamp:   m.timestamp,
				active:      m.active,
				compacted:   m.compacted,
				rescuedTier: tier,
			})
		}

		isOrphanKanban := s.source.Valid && s.source.String == "kanban" &&
			s.endReason.Valid && (s.endReason.String == "ws_orphan_reap" || s.endReason.String == "startup_orphan_reap") &&
			substantiveTurns == 0
		if isOrphanKanban {
			report.SessionsExcluded++
			continue
		}

		keptSessions = append(keptSessions, s)
		keptMessages = append(keptMessages, candidateMsgs...)
		unrecovered = append(unrecovered, candidateUnrec...)
		report.RescuedTier1 += t1
		report.RescuedTier2 += t2
		report.RescuedTier3 += t3
	}

	sort.Slice(unrecovered, func(i, j int) bool {
		return unrecovered[i].MessageID < unrecovered[j].MessageID
	})
	return keptSessions, keptMessages, unrecovered
}

func commitArchiveOutputsAtomically(
	ctx context.Context,
	absOutDataDir, archivePath, unrecoveredPath string,
	keptSessions []sourceSession,
	keptMessages []archivedMessage,
	unrecovered []unrecoveredRecord,
	src legacySources,
) (counts archiveWriteCounts, retErr error) {
	if err := os.MkdirAll(absOutDataDir, 0o700); err != nil {
		return counts, fmt.Errorf("migrate: mkdir out-data-dir %s: %w", absOutDataDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o700); err != nil {
		return counts, fmt.Errorf("migrate: mkdir archive dir %s: %w", filepath.Dir(archivePath), err)
	}

	runID := ulid.Make().String()
	tmpArchive := archivePath + ".tmp-" + runID
	tmpJSONL := unrecoveredPath + ".tmp-" + runID
	archiveCommitted := false
	jsonlCommitted := false
	defer func() {
		if !archiveCommitted {
			removeIfExists(tmpArchive, &retErr)
			removeIfExists(tmpArchive+"-journal", &retErr)
			removeIfExists(tmpArchive+"-wal", &retErr)
			removeIfExists(tmpArchive+"-shm", &retErr)
		}
		if !jsonlCommitted {
			removeIfExists(tmpJSONL, &retErr)
		}
	}()

	counts, err := writeArchiveDB(ctx, tmpArchive, keptSessions, keptMessages, src.runs, src.nodes, src.edges, src.flowEvents, src.kanbanTasks)
	if err != nil {
		return counts, err
	}
	if err := writeUnrecoveredJSONL(tmpJSONL, unrecovered); err != nil {
		return counts, err
	}
	if err := os.Chmod(tmpArchive, 0o444); err != nil {
		return counts, fmt.Errorf("migrate: chmod 0444 %s: %w", tmpArchive, err)
	}
	if err := os.Rename(tmpArchive, archivePath); err != nil {
		return counts, fmt.Errorf("migrate: rename archive %s -> %s: %w", tmpArchive, archivePath, err)
	}
	archiveCommitted = true
	if err := procutil.SyncDir(filepath.Dir(archivePath)); err != nil {
		return counts, fmt.Errorf("migrate: %w", err)
	}

	if err := os.Chmod(tmpJSONL, 0o600); err != nil {
		return counts, fmt.Errorf("migrate: chmod 0600 %s: %w", tmpJSONL, err)
	}
	if err := os.Rename(tmpJSONL, unrecoveredPath); err != nil {
		return counts, fmt.Errorf("migrate: rename jsonl %s -> %s: %w", tmpJSONL, unrecoveredPath, err)
	}
	jsonlCommitted = true
	if err := procutil.SyncDir(filepath.Dir(unrecoveredPath)); err != nil {
		return counts, fmt.Errorf("migrate: %w", err)
	}
	return counts, nil
}

// ImportHermes imports legacy state.db (and optional runs.db and kanban.db) read-only into an
// atomic 0444 SQLite archive plus an atomic 5-field migration-unrecovered.jsonl audit log.
func ImportHermes(ctx context.Context, opts ImportOptions) (report ImportReport, retErr error) {
	absOutDataDir, archivePath, unrecoveredPath, err := resolveImportPaths(opts)
	if err != nil {
		return report, err
	}
	report.ArchiveDBPath = archivePath
	report.UnrecoveredPath = unrecoveredPath

	src, err := loadAllLegacySources(ctx, opts)
	if err != nil {
		return report, err
	}
	report.CorruptRanges = src.corruptRanges

	keptSessions, keptMessages, unrecovered := filterAndRescueSessions(src.sessions, src.msgsBySession, &report)

	counts, err := commitArchiveOutputsAtomically(ctx, absOutDataDir, archivePath, unrecoveredPath, keptSessions, keptMessages, unrecovered, src)
	if err != nil {
		return report, err
	}
	report.SessionsArchived = counts.sessions
	report.MessagesArchived = counts.messages
	report.FlowRunsArchived = counts.flowRuns
	report.FlowNodesArchived = counts.flowNodes
	report.FlowEdgesArchived = counts.flowEdges
	report.FlowEventsArchived = counts.flowEvents
	report.KanbanTasksArchived = counts.kanbanTasks
	return report, nil
}

func removeIfExists(path string, retErr *error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		*retErr = errors.Join(*retErr, fmt.Errorf("migrate: cleanup temp %s: %w", path, err))
	}
}

func checkOutputSourceCollision(archivePath string, sourcePaths ...string) error {
	outInfo, err := os.Stat(archivePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("migrate: stat out-archive-db %s: %w", archivePath, err)
	}
	for _, src := range sourcePaths {
		if strings.TrimSpace(src) == "" {
			continue
		}
		srcInfo, serr := os.Stat(src)
		if serr != nil {
			continue
		}
		if os.SameFile(outInfo, srcInfo) {
			return fmt.Errorf("migrate: --out-archive-db (%s) must not overwrite source DB (%s)", archivePath, src)
		}
	}
	return nil
}
